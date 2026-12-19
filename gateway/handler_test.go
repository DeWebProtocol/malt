package gateway_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/gateway"
	"github.com/dewebprotocol/malt-client/node"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/nodeapi/nodetest"
	"github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/badger"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-client/transport"
	"github.com/dewebprotocol/malt-core/auth/commitment/ipa"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	sdk "github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

const token = "local-test-owner-token-0123456789abcdef"

type roundTrip struct{ http.Handler }

func (m roundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	w := httptest.NewRecorder()
	m.ServeHTTP(w, r)
	if r.Body != nil {
		_ = r.Body.Close()
	}
	return w.Result(), nil
}

func fixture(t *testing.T, kv kvstore.KVStore) (*transport.Client, http.Handler) {
	t.Helper()
	return fixtureForBucket(t, kv, "")
}

func fixtureForBucket(t *testing.T, kv kvstore.KVStore, layout string) (*transport.Client, http.Handler) {
	t.Helper()
	n, err := node.Open(t.Context(), node.Config{KV: kv, BucketID: "bkt_docs", Layout: layout})
	if err != nil {
		t.Fatal(err)
	}
	h, err := gateway.NewHandler(n, token)
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := transport.New(transport.Options{BaseURL: "https://node.test", HTTPClient: &http.Client{Transport: roundTrip{h}}, TenantBearerToken: token, BucketID: n.BucketID(), CommitKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return c, h
}

func TestSelfHostedNodeContract(t *testing.T) {
	client := func(t *testing.T) *transport.Client {
		store := memory.New()
		t.Cleanup(func() { _ = store.Close() })
		c, _ := fixture(t, store)
		return c
	}
	nodetest.RunCAS(t, func(t *testing.T) nodeapi.CAS { return client(t) })
	nodetest.RunAuthentication(t, func(t *testing.T) nodetest.AuthenticationService { return client(t) })
	nodetest.RunDataset(t, func(t *testing.T) nodetest.DatasetFixture {
		c := client(t)
		return nodetest.DatasetFixture{Branch: c, CAS: c, Writer: c}
	})
}

func TestNodeAccess(t *testing.T) {
	store := memory.New()
	defer store.Close()
	client, h := fixture(t, store)
	for _, tc := range []struct {
		method, path, auth, body string
		status                   int
	}{
		{"GET", "/v1/buckets/bkt_docs/head", "", "", 401},
		{"GET", "/v1/buckets/bkt_docs/head/events", "", "", 401},
		{"GET", "/v1/buckets/bkt_docs/head", "Bearer wrong", "", 401},
		{"GET", "/v1/buckets/bkt_docs/branches?since=1", "", "", 401},
		{"POST", "/v1/buckets/bkt_docs/cas", "", "content", 401},
		{"GET", "/v1/buckets/foreign/head", "Bearer " + token, "", 404},
		{"GET", "/v1/buckets/bkt_docs/head", "Bearer " + token, "", 200},
		{"POST", "/v1/buckets/bkt_docs/push", "Bearer " + token, `{"push_id":"unsigned","candidate_root":"bafkqaaa"}`, 400},
		{"POST", "/v1/buckets/bkt_docs/authentication/updates", "Bearer " + token, `{"r0":"","r0":"","r1":"bad"}`, 400},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.auth != "" {
			r.Header.Set("Authorization", tc.auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s %s got %d, want %d", tc.method, tc.path, w.Code, tc.status)
		}
	}
	if alg, err := client.DefaultBackend(t.Context()); err != nil || alg != maltcid.BackendKindKZG {
		t.Fatalf("unexpected default %v: %v", alg, err)
	}
	inline := cid.MustParse("bafkqaaa")
	if b, err := client.Get(t.Context(), inline); err != nil || len(b) != 0 {
		t.Fatalf("inline read: %v, %v", b, err)
	}
	if ok, err := client.Has(t.Context(), inline); err != nil || !ok {
		t.Fatalf("inline has: %v, %v", ok, err)
	}
	if ok, err := client.HasBatch(t.Context(), []cid.Cid{inline}); err != nil || len(ok) != 1 || !ok[0] {
		t.Fatalf("inline batch has: %v, %v", ok, err)
	}
	b, err := client.GetBucket(t.Context())
	if err != nil || b.Layout != "flat-v1" {
		t.Fatalf("read Bucket: %v %v", b, err)
	}
	head, err := client.ObserveHead(t.Context())
	if err != nil || head.Revision != 0 {
		t.Fatalf("head after rejected push = %v %v", head, err)
	}
}

func TestConditionalBranchList(t *testing.T) {
	store := memory.New()
	defer store.Close()
	client, h := fixture(t, store)
	read := func(query string, status int) []byte {
		t.Helper()
		r := httptest.NewRequest("GET", "/v1/buckets/bkt_docs/branches"+query, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("GET branches%s = %d, %v", query, w.Code, w.Header())
		}
		return w.Body.Bytes()
	}
	for _, query := range []string{"?since", "?since=0", "?since=-1", "?since=1.0", "?since=%2B1", "?since=1&since=1", "?since=18446744073709551616", "?since=%zz"} {
		read(query, http.StatusBadRequest)
	}
	var initial nodeapi.RefSnapshot
	if err := json.Unmarshal(read("", 200), &initial); err != nil || initial.DefaultBranch != "main" || initial.Revision != 1 || len(initial.Branches) != 1 || initial.Unchanged {
		t.Fatalf("initial snapshot = %+v, %v", initial, err)
	}
	var hit map[string]any
	if err := json.Unmarshal(read("?since=1", 200), &hit); err != nil || len(hit) != 2 || hit["revision"] != float64(1) || hit["unchanged"] != true {
		t.Fatalf("unchanged response = %+v, %v", hit, err)
	}
	if _, err := client.CreateBucketBranch(t.Context(), "feature", ""); err != nil {
		t.Fatal(err)
	}
	var changed nodeapi.RefSnapshot
	if err := json.Unmarshal(read("?since=1", 200), &changed); err != nil || changed.Revision != 2 || len(changed.Branches) != 2 || changed.Unchanged {
		t.Fatalf("changed snapshot = %+v, %v", changed, err)
	}
	if err := changed.Validate("bkt_docs", 1); err != nil {
		t.Fatal(err)
	}
}

func TestReopenBucket(t *testing.T) {
	path := t.TempDir()
	open := func() (*transport.Client, kvstore.KVStore) {
		db, err := badger.New(badger.WithPath(path))
		if err != nil {
			t.Fatal(err)
		}
		c, _ := fixture(t, db)
		return c, db
	}
	c, db := open()
	data := []byte("persistent payload")
	expected, err := cid.Prefix{Version: 1, Codec: cid.Raw, MhType: 0x12, MhLength: 32}.Sum(data)
	if err != nil {
		t.Fatal(err)
	}
	scheme, err := ipa.NewCommitterScheme(ipa.ProfileDirect)
	if err != nil {
		t.Fatal(err)
	}
	reg := engine.NewRegistry()
	if err := reg.Register(scheme); err != nil {
		t.Fatal(err)
	}
	candidate, err := sdk.Prepare(t.Context(), engine.New(reg), engine.State{
		Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.IPA256},
		Entries:    []engine.Entry{{Label: []byte("file"), Target: expected}},
	})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := sdk.Prepare(t.Context(), engine.New(reg), engine.State{
		Descriptor: candidate.State.Descriptor, Entries: []engine.Entry{{Label: []byte("child"), Target: cid.MustParse(candidate.Root)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.MaterializeAuthentication(t.Context(), parent); err == nil {
		t.Fatal("accepted missing child")
	}
	if _, err := c.MaterializeAuthentication(t.Context(), candidate); err == nil {
		t.Fatal("accepted a missing payload")
	}
	key, err := c.Put(t.Context(), data)
	if err != nil {
		t.Fatal(err)
	}
	if !key.Equals(expected) {
		t.Fatalf("CID mismatch: %v != %v", key, expected)
	}
	root, err := c.MaterializeAuthentication(t.Context(), candidate)
	if err != nil {
		t.Fatal(err)
	}
	push, err := c.ApplyCandidate(t.Context(), nodeapi.ApplyRequest{OperationID: "persist", CandidateRoot: root.String()})
	if err != nil {
		t.Fatal(err)
	}
	if push.BucketHead == nil || push.BucketHead.Revision != 2 || !push.BucketHead.Covers(*push) {
		t.Fatalf("missing push snapshot: %+v", push)
	}
	if _, err := c.CreateBucketBranch(t.Context(), "topic", push.Commit.ID); err != nil {
		t.Fatal(err)
	}
	replay, err := c.ApplyCandidate(t.Context(), nodeapi.ApplyRequest{OperationID: "persist", CandidateRoot: root.String()})
	if err != nil || replay.Head != push.Head || replay.Commit.ID != push.Commit.ID || replay.BucketHead == nil || replay.BucketHead.Revision != 3 || len(replay.BucketHead.Branches) != 2 {
		t.Fatalf("replay lost the receipt or returned stale refs: %+v, %v", replay, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	c, db = open()
	defer db.Close()
	head, err := c.ObserveHead(t.Context())
	if err != nil || head.Root != root.String() || head.CommitID != push.Head.CommitID {
		t.Fatalf("head changed: %v, %v", head, err)
	}
	if _, err := c.AuthenticationCandidate(t.Context(), root); err != nil {
		t.Fatalf("restore ArcSet: %v", err)
	}
	result, err := c.Get(t.Context(), key)
	if err != nil || !bytes.Equal(result, data) {
		t.Fatalf("read blob: %v, %v", result, err)
	}
}

func TestPrivateListenerOnly(t *testing.T) {
	for _, address := range []string{"0.0.0.0:8080", ":8080", "[::]:8080", "example.org:443"} {
		if err := gateway.Serve(t.Context(), gateway.Config{Listen: address}); err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Fatalf("address %q: %v", address, err)
		}
	}
}

func TestInvalidTokenDoesNotInitializeStore(t *testing.T) {
	dir := t.TempDir()
	cfg := gateway.Config{Data: filepath.Join(dir, "node"), TokenFile: filepath.Join(dir, "owner.token"), BucketID: "docs"}
	for _, token := range []string{"", "short", strings.Repeat("a", 32) + " b", strings.Repeat("a", 4097)} {
		if err := os.WriteFile(cfg.TokenFile, []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
		if err := gateway.Serve(t.Context(), cfg); err == nil {
			t.Fatal("invalid token accepted")
		}
		if _, err := os.Stat(cfg.Data); !os.IsNotExist(err) {
			t.Fatalf("data directory created: %v", err)
		}
	}
}
