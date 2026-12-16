package transport

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSignedPushRoundTrip(t *testing.T) {
	var saved nodeapi.Commit
	_, gatewayKey, _ := ed25519.GenerateKey(nil)
	info := nodeapi.SigningInfo{Author: "alice", MergeKey: base64.RawURLEncoding.EncodeToString(gatewayKey.Public().(ed25519.PublicKey))}
	calls := 0
	rt := updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch r.URL.Path {
		case "/v1/buckets/book/signing-info":
			json.NewEncoder(w).Encode(info)
		case "/v1/buckets/book/push":
			var req nodeapi.ApplyRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SignedCommit == nil {
				t.Fatal("unsigned push", err)
			}
			c := *req.SignedCommit
			if err := nodeapi.VerifyApplyCommit("book", "alice", req, c); err != nil {
				t.Fatal(err)
			}
			if calls == 0 {
				saved = c
			} else if c.ID != saved.ID {
				t.Fatal("lost frozen signature")
			}
			calls++
			if calls == 3 {
				c.Signature += "a"
			}
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(nodeapi.ApplyResult{Status: "fast_forward", Candidate: c, Commit: c, Head: nodeapi.ObservedHead{DatasetID: "book", Name: "main", Kind: "main", State: "open", CommitID: c.ID, Root: c.Root, Revision: 1, CreatedAt: c.CreatedAt, UpdatedAt: c.CreatedAt}})
		default:
			t.Fatal(r.URL)
		}
		return w.Result(), nil
	})
	newClient := func() *Client {
		c, err := New(Options{BaseURL: "https://test.invalid", BucketID: "book", TenantBearerToken: "example", HTTPClient: &http.Client{Transport: rt}})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := newClient()
	req := nodeapi.ApplyRequest{OperationID: "write", CandidateRoot: "bafkqaaa"}
	if _, err := c.ApplyCandidate(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	req.SignedCommit = &saved
	c = newClient()
	if _, err := c.ApplyCandidate(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ApplyCandidate(t.Context(), req); err == nil {
		t.Fatal("accepted invalid receipt")
	}
}
