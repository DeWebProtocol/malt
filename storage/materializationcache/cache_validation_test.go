package materializationcache

import (
	"fmt"
	"testing"

	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	nodesmemory "github.com/dewebprotocol/malt-core/auth/arcset/materializer/memory"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/auth/commitment/kzg"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
)

func TestCacheRejectsChecksumValidRootInconsistentDiskRecord(t *testing.T) {
	store := memory.New()
	backends := cacheTestBackends(t)
	ref, values := cacheTestNode(t, backends, map[int]cid.Cid{9: cacheTestRoot(t, 0x62)})
	poisoned, err := newNodeRecord(ref, changedCacheNode(t, backends, map[int]cid.Cid{9: cacheTestRoot(t, 0x63)}))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := encodeNodeRecord(poisoned)
	if err != nil {
		t.Fatal(err)
	}
	id := recordID("scope-poison", ref)
	if err := store.Put(t.Context(), dataKey(id), encoded); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(t.Context(), metaKey(id), encodeMeta(1, int64(len(encoded)))); err != nil {
		t.Fatal(err)
	}

	cache, err := New(t.Context(), store, Config{MemoryBytes: 1 << 20, DiskPayloadBytes: 1 << 20, WriteQueue: 4}, backends)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	source := &countingNodes{values: values}
	wrapped := cache.Wrap("scope-poison", source)
	for range 2 {
		got, err := wrapped.GetNode(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		assertCacheValues(t, got, values)
	}
	if source.calls() != 1 {
		t.Fatalf("source GetNode calls = %d, want one fallback followed by a validated memory hit", source.calls())
	}
}

func TestCacheStoresRootBoundEmptyNode(t *testing.T) {
	backends := cacheTestBackends(t)
	ref, values := cacheTestNode(t, backends, nil)
	cache, err := New(t.Context(), memory.New(), Config{MemoryBytes: 1 << 20, DiskPayloadBytes: 1 << 20, WriteQueue: 4}, backends)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	source := &countingNodes{values: values}
	wrapped := cache.Wrap("scope-empty", source)
	for range 2 {
		got, err := wrapped.GetNode(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		assertCacheValues(t, got, values)
	}
	if source.calls() != 1 {
		t.Fatalf("empty-node source GetNode calls = %d, want one followed by a memory hit", source.calls())
	}
}

func cacheTestBackends(t *testing.T) map[maltcid.BackendKind]commitment.Backend {
	t.Helper()
	scheme, err := kzg.NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	return map[maltcid.BackendKind]commitment.Backend{maltcid.BackendKindKZG: scheme}
}

func cacheTestNode(t *testing.T, backends map[maltcid.BackendKind]commitment.Backend, slots map[int]cid.Cid) (maltcid.NodeRef, []commitment.Cell) {
	t.Helper()
	profiles := engine.NewRegistry()
	scheme, ok := backends[maltcid.BackendKindKZG].(engine.Profile)
	if !ok {
		t.Fatal("KZG profile missing")
	}
	if err := profiles.Register(scheme); err != nil {
		t.Fatal(err)
	}
	e := engine.New(profiles)
	nodes := nodesmemory.NewNodes()
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, Entries: []engine.Entry{}}
	for index, target := range slots {
		state.Entries = append(state.Entries, engine.Entry{Label: []byte(fmt.Sprint(index)), Target: target})
	}
	root, err := e.Build(t.Context(), state, nodes)
	if err != nil {
		t.Fatal(err)
	}
	ref, _, err := maltcid.RootNode(root)
	if err != nil {
		t.Fatal(err)
	}
	cells, err := nodes.GetNode(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	return ref, cells
}

// Substitute a different well-formed vector at the selected NodeRef. The
// packed format and checksum remain valid; commitment verification must fail.
func changedCacheNode(t *testing.T, backends map[maltcid.BackendKind]commitment.Backend, slots map[int]cid.Cid) []commitment.Cell {
	_, cells := cacheTestNode(t, backends, slots)
	return cells
}
