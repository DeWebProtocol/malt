package materializationcache

import (
	"bytes"
	"context"
	"sync"
	"testing"

	cachebadger "github.com/dewebprotocol/malt-client/storage/kv/badger"
	"github.com/dewebprotocol/malt-core/auth/arcset/materializer"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
)

func TestCacheUsesMemoryThenPackedDiskWithoutReadingSourceAgain(t *testing.T) {
	cachePath := t.TempDir()
	cacheStore, err := cachebadger.New(cachebadger.WithPath(cachePath))
	if err != nil {
		t.Fatal(err)
	}
	backends := cacheTestBackends(t)
	ref, values := cacheTestNode(t, backends, map[int]cid.Cid{
		7:    cacheTestRoot(t, 0x42),
		4095: cacheTestRoot(t, 0x43),
	})
	source := &countingNodes{values: values}
	cache, err := New(t.Context(), cacheStore, Config{MemoryBytes: 1 << 20, DiskPayloadBytes: 1 << 20, WriteQueue: 4}, backends)
	if err != nil {
		t.Fatal(err)
	}
	wrapped := cache.Wrap("scope-a", source)

	first, err := wrapped.GetNode(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	second, err := wrapped.GetNode(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if source.calls() != 1 {
		t.Fatalf("source GetNode calls = %d, want 1 after memory hit", source.calls())
	}
	assertCacheValues(t, first, values)
	assertCacheValues(t, second, values)
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}

	cacheStore, err = cachebadger.New(cachebadger.WithPath(cachePath))
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := New(t.Context(), cacheStore, Config{MemoryBytes: 1 << 20, DiskPayloadBytes: 1 << 20, WriteQueue: 4}, backends)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	coldSource := new(countingNodes)
	fromDisk, err := reopened.Wrap("scope-a", coldSource).GetNode(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if coldSource.calls() != 0 {
		t.Fatalf("source GetNode calls after restart = %d, want packed disk hit", coldSource.calls())
	}
	assertCacheValues(t, fromDisk, values)
}

func TestCacheCorruptionFallsBackToAuthoritativeSource(t *testing.T) {
	cachePath := t.TempDir()
	cacheStore, err := cachebadger.New(cachebadger.WithPath(cachePath))
	if err != nil {
		t.Fatal(err)
	}
	backends := cacheTestBackends(t)
	ref, values := cacheTestNode(t, backends, map[int]cid.Cid{9: cacheTestRoot(t, 0x52)})
	first, err := New(t.Context(), cacheStore, Config{MemoryBytes: 1 << 20, DiskPayloadBytes: 1 << 20, WriteQueue: 4}, backends)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Wrap("scope-b", &countingNodes{values: values}).GetNode(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	cacheStore, err = cachebadger.New(cachebadger.WithPath(cachePath))
	if err != nil {
		t.Fatal(err)
	}
	id := recordID("scope-b", ref)
	if err := cacheStore.Put(t.Context(), dataKey(id), []byte("corrupt")); err != nil {
		t.Fatal(err)
	}

	reopened, err := New(t.Context(), cacheStore, Config{MemoryBytes: 1 << 20, DiskPayloadBytes: 1 << 20, WriteQueue: 4}, backends)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	source := &countingNodes{values: values}
	got, err := reopened.Wrap("scope-b", source).GetNode(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if source.calls() != 1 {
		t.Fatalf("source GetNode calls = %d, want fallback after corrupt disk record", source.calls())
	}
	assertCacheValues(t, got, values)
}

func cacheTestRoot(t *testing.T, fill byte) cid.Cid {
	t.Helper()
	root, err := maltcid.NewRoot(maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, bytes.Repeat([]byte{fill}, maltcid.KZGCommitmentSize))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func assertCacheValues(t *testing.T, got, want []commitment.Cell) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("cached cells = %d, want %d", len(got), len(want))
	}
	for index, expected := range want {
		if !bytes.Equal(got[index], expected) {
			t.Fatalf("cached cell %d differs", index)
		}
	}
}

type countingNodes struct {
	mu     sync.Mutex
	gets   int
	values []commitment.Cell
}

func (n *countingNodes) calls() int { n.mu.Lock(); defer n.mu.Unlock(); return n.gets }
func (n *countingNodes) GetNode(context.Context, maltcid.NodeRef) ([]commitment.Cell, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.gets++
	return commitment.CloneCells(n.values), nil
}

var _ materializer.NodeLookup = (*countingNodes)(nil)
