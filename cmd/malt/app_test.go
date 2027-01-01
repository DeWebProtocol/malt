package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dewebprotocol/malt-client/transport"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

func TestExportAppRequiresExplicitDelegation(t *testing.T) {
	root, err := maltcid.NewRoot(maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, make([]byte, 48))
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/v1/buckets/example" || r.Header.Get("Authorization") != "Bearer maltro.test.secret" {
			t.Error("unexpected request")
		}
		http.Error(w, "must not expose gateway reply", http.StatusForbidden)
	}))
	defer server.Close()
	grant := fmt.Sprintf(`{"gateway":%q,"bucket_id":"example","token":"maltro.test.secret"}`, server.URL)
	for _, input := range []string{"", strings.Replace(grant, "gateway", "Gateway", 1), strings.Replace(grant, "{", `{"Gateway":"https://invalid.example",`, 1), strings.Replace(grant, "maltro.", "maltgw.", 1), strings.Replace(grant, "example", "other", 1), grant} {
		var result bytes.Buffer
		err := exportApp(t.Context(), strings.NewReader(input), &result, "example", root.String())
		if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "gateway reply") || result.Len() != 0 {
			t.Fatal("expected redacted error and no output")
		}
	}
	if requests.Load() != 1 {
		t.Fatal(requests.Load())
	}
}

func TestExportAppThrottledReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, err := maltcid.NewRoot(maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, make([]byte, maltcid.KZGCommitmentSize))
		if err != nil {
			t.Fatal(err)
		}
		const base = "/api/v1/buckets/example"
		const grant = `{"gateway":"https://example.test/api","bucket_id":"example","token":"maltro.test.secret"}`
		const metadata = `{"id":"example","tenant_id":"tenant","role":"reader","layout":"rooted-v1","state":"active","name":"Todo"}`
		previous := http.DefaultTransport
		defer func() { http.DefaultTransport = previous }()
		var calls int
		var query []byte
		start := time.Now()
		http.DefaultTransport = archiveHTTP(func(req *http.Request) (*http.Response, error) {
			calls++
			code, body := http.StatusTooManyRequests, "private gateway detail"
			if req.Header.Get("Authorization") != "Bearer maltro.test.secret" || req.URL.Host != "example.test" {
				t.Fatal("delegation changed")
			}
			switch calls {
			case 1, 2:
				if req.Method != "GET" || req.URL.RequestURI() != base {
					t.Fatal("wrong metadata request")
				}
				if calls == 2 {
					code, body = http.StatusOK, metadata
				}
			case 3, 4:
				if req.Method != "POST" || req.URL.RequestURI() != base+"/authentication/query" {
					t.Fatal("unexpected request")
				}
				raw, err := io.ReadAll(req.Body)
				req.Body.Close()
				var q protocol.AuthenticationRequest
				if err != nil || json.Unmarshal(raw, &q) != nil || q.Root != root.String() || q.Operation != "resolve" {
					t.Fatal("wrong query")
				}
				if calls == 3 {
					query = raw
				} else {
					if !bytes.Equal(query, raw) {
						t.Fatal("changed query on retry")
					}
					code = http.StatusForbidden
				}
			default:
				t.Fatal("retried a refusal")
			}
			return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		var out bytes.Buffer
		err = exportApp(t.Context(), strings.NewReader(grant), &out, "example", root.String())
		if err == nil || err.Error() != `{"code":"DENIED"}` || calls != 4 || out.Len() != 0 || time.Since(start) < 500*time.Millisecond {
			t.Fatalf("unexpected export response after %d calls: %v", calls, err)
		}
	})
}

func TestExportAppCASBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const body = "verified bytes"
		digest, err := mh.Sum([]byte(body), mh.SHA2_256, -1)
		if err != nil {
			t.Fatal(err)
		}
		key := cid.NewCidV1(cid.Raw, digest)
		var calls int
		code := http.StatusTooManyRequests
		mock := archiveHTTP(func(req *http.Request) (*http.Response, error) {
			if req.Method != "GET" || req.URL.RequestURI() != "/v1/buckets/example/cas/"+key.String() {
				t.Fatal("unexpected CAS request")
			}
			calls++
			status := code
			if calls == 1 {
				status = http.StatusTooManyRequests
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		client, err := transport.New(transport.Options{BaseURL: "https://example.test", BucketID: "example", TenantBearerToken: "maltro.test.secret", HTTPClient: &http.Client{Transport: mock}})
		if err != nil {
			t.Fatal(err)
		}
		check := func(ctx context.Context, status, want int, elapsed time.Duration) error {
			t.Helper()
			calls, code = 0, status
			start := time.Now()
			data, err := (&appExportReads{gateway: client}).Get(ctx, key)
			if calls != want || time.Since(start) != elapsed || err == nil && string(data) != body {
				t.Fatalf("status %d: calls=%d elapsed=%s err=%v", status, calls, time.Since(start), err)
			}
			return err
		}
		if err := check(t.Context(), 200, 2, 200*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		for _, status := range []int{401, 403, 404, 500} {
			var e *transport.Error
			if err := check(t.Context(), status, 2, 200*time.Millisecond); !errors.As(err, &e) || e.StatusCode != status {
				t.Fatalf("did not preserve HTTP %d: %v", status, err)
			}
		}
		if err := check(t.Context(), 429, 5, 3*time.Second); err == nil {
			t.Fatal("accepted an exhausted retry")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if err := check(ctx, 429, 1, 50*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
}

func TestExportAppSustainedReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Simulate the two reads per ordinary record after the initial burst.
		source := new(appExportReads)
		var next time.Time
		rejected := 0
		for i := 0; i < 512*2; i++ {
			_, err := readApp(t.Context(), source, func() (int, error) {
				if i >= 30 && time.Now().Before(next) {
					rejected++
					return 0, &transport.Error{StatusCode: http.StatusTooManyRequests}
				}
				next = time.Now().Add(100 * time.Millisecond)
				return i, nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		if rejected != 1 {
			t.Fatalf("received %d throttled responses", rejected)
		}
	})
}
