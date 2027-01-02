package transport

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dewebprotocol/malt-client/nodeapi"
)

func TestInlineCapability(t *testing.T) {
	var b Bucket
	for _, data := range []string{
		`{"inline_raw":true,"encryption":"e2ee"}`, `{"Inline_Raw":true}`,
		`{"inline_raw":null}`, `{"inline_raw":false,"inline_raw":true}`,
		`{"role":"reader","Role":"writer"}`, `{"state":"read_only","State":"active"}`,
		`{"tenant_id":"owner","Tenant_ID":"guest"}`,
	} {
		if json.Unmarshal([]byte(data), &b) == nil {
			t.Fatal("ambiguous capability accepted", data)
		}
	}
	if err := json.Unmarshal([]byte(`{"inline_raw":true}`), &b); err != nil || !b.InlineRaw {
		t.Fatal(err)
	}
}

func TestPinnedBucketRejectsFormatDriftBeforeUpload(t *testing.T) {
	for _, tc := range []struct {
		name, metadata string
		encryption     BucketEncryption
	}{
		{"unexpected-encryption", `"layout":"flat-v1","encryption":"e2ee"`, ""},
		{"encryption-removed", `"layout":"flat-v1"`, BucketEncryptionE2EE},
		{"invalid-encryption", `"layout":"flat-v1","encryption":"unknown"`, ""},
		{"null", `"layout":"flat-v1","encryption":null`, ""},
		{"duplicate", `"layout":"flat-v1","encryption":"e2ee","encryption":""`, ""},
		{"mixed-case", `"layout":"flat-v1","encryption":"e2ee","Encryption":""`, ""},
		{"layout", `"layout":"rooted-v1"`, ""},
		{"wrong-bucket", `"layout":"flat-v1","id":"other"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checks := 0
			rt := updateRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" || r.URL.Path != "/api/v1/buckets/docs" || r.Header.Get("Authorization") != "Bearer token" {
					t.Fatalf("unexpected request: %v %v", r.Method, r.URL)
				}
				checks++
				w := httptest.NewRecorder()
				fmt.Fprintf(w, `{"id":"docs","tenant_id":"team","name":"Docs","role":"owner",%s}`, tc.metadata)
				return w.Result(), nil
			})
			c, err := New(Options{BaseURL: "https://test.invalid/api", HTTPClient: &http.Client{Transport: rt}, BucketID: "docs", TenantBearerToken: "token", ExpectedBucketFormat: &BucketFormat{Layout: BucketLayoutFlatV1, Encryption: tc.encryption}})
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if _, err := c.Put(t.Context(), []byte("untouched")); err == nil {
					t.Fatal("attempted a write with conflicting metadata")
				}
			}
			if checks != 2 {
				t.Fatalf("expected a fresh metadata check on retry, got %d", checks)
			}
		})
	}
}

func TestCreateBucketRequiresMatchingEncryption(t *testing.T) {
	calls := 0
	rt := updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["encryption"] != "e2ee" || body["layout"] != "flat-v1" {
			t.Fatalf("create body: %v", body)
		}
		w := httptest.NewRecorder()
		result := Bucket{ID: "docs", TenantID: "team", Name: "Docs", Role: "owner", Layout: BucketLayoutFlatV1}
		if calls == 1 {
			result.Encryption = BucketEncryptionE2EE
		}
		_ = json.NewEncoder(w).Encode(result)
		return w.Result(), nil
	})
	c, err := New(Options{BaseURL: "https://test.invalid", HTTPClient: &http.Client{Transport: rt}, TenantBearerToken: "token"})
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []BucketFormat{{Layout: BucketLayoutRootedV1, Encryption: BucketEncryptionE2EE}, {Encryption: "other"}} {
		if _, err := c.CreateBucketWithFormat(t.Context(), "Docs", invalid); err == nil || calls != 0 {
			t.Fatal("invalid format reached Gateway")
		}
	}
	format := BucketFormat{Encryption: BucketEncryptionE2EE}
	if b, err := c.CreateBucketWithFormat(t.Context(), "Docs", format); err != nil || b.Encryption != format.Encryption {
		t.Fatalf("Bucket %v, err=%v", b, err)
	}
	if _, err := c.CreateBucketWithFormat(t.Context(), "Docs", format); err == nil {
		t.Fatal("accepted encryption downgrade")
	}
}

func TestLocalCommitUsesNoNetworkAndPushRechecksPrincipal(t *testing.T) {
	calls := 0
	rt := updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" || r.URL.Path != "/v1/buckets/docs/signing-info" {
			t.Fatalf("unexpected request: %v", r.URL)
		}
		w := httptest.NewRecorder()
		_ = json.NewEncoder(w).Encode(nodeapi.SigningInfo{Author: "alice", MergeKey: "merge"})
		return w.Result(), nil
	})
	c, err := New(Options{BaseURL: "https://test.invalid", HTTPClient: &http.Client{Transport: rt}, BucketID: "docs", TenantBearerToken: "token"})
	if err != nil {
		t.Fatal(err)
	}
	author, err := c.SigningAuthor(t.Context())
	if err != nil || author != "alice" || calls != 1 {
		t.Fatalf("signing identity %q: %v", author, err)
	}
	req := nodeapi.ApplyRequest{OperationID: "offline", CandidateRoot: "bafkqaaa"}
	commit, err := c.PrepareLocalCommit(t.Context(), req, "bob")
	if err != nil || calls != 1 || commit.Author != "bob" || nodeapi.VerifyCommit(*commit) != nil {
		t.Fatalf("local commit %+v, calls=%d err=%v", commit, calls, err)
	}
	req.SignedCommit = commit
	if _, err := c.ApplyCandidate(t.Context(), req); err == nil || calls != 2 {
		t.Fatalf("wrong principal allowed to push: %v calls=%d", err, calls)
	}
}
