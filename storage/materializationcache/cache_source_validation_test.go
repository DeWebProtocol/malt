package materializationcache

import (
	"testing"

	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	cid "github.com/ipfs/go-cid"
)

func TestCacheDoesNotStoreRootInconsistentSourceResult(t *testing.T) {
	backends := cacheTestBackends(t)
	ref, values := cacheTestNode(t, backends, map[int]cid.Cid{5: cacheTestRoot(t, 0x72)})
	wrongValues := changedCacheNode(t, backends, map[int]cid.Cid{5: cacheTestRoot(t, 0x73)})
	cache, err := New(t.Context(), memory.New(), Config{MemoryBytes: 1 << 20, DiskPayloadBytes: 1 << 20, WriteQueue: 4}, backends)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	source := &countingNodes{values: wrongValues}
	wrapped := cache.Wrap("scope-source-poison", source)

	first, err := wrapped.GetNode(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	assertCacheValues(t, first, wrongValues)
	source.mu.Lock()
	source.values = values
	source.mu.Unlock()

	for range 2 {
		got, err := wrapped.GetNode(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		assertCacheValues(t, got, values)
	}
	if source.calls() != 2 {
		t.Fatalf("source GetNode calls = %d, want invalid source bypass, repaired source read, then memory hit", source.calls())
	}
}
