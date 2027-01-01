package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/maltcid"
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
