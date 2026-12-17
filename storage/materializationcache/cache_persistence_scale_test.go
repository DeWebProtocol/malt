package materializationcache

import (
	"errors"
	"fmt"
	"testing"

	"github.com/dewebprotocol/malt-client/storage/kv"
	cachebadger "github.com/dewebprotocol/malt-client/storage/kv/badger"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	cid "github.com/ipfs/go-cid"
)

func TestBulkAsyncPersistenceDrainsAndSurvivesRestart(t *testing.T) {
	const recordCount = 512
	cachePath := t.TempDir()
	backends := cacheTestBackends(t)
	ref, values := cacheTestNode(t, backends, map[int]cid.Cid{23: cacheTestRoot(t, 0x92)})
	record, err := newNodeRecord(ref, values)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := encodeNodeRecord(record)
	if err != nil {
		t.Fatal(err)
	}
	store, err := cachebadger.New(cachebadger.WithPath(cachePath))
	if err != nil {
		t.Fatal(err)
	}
	cache, err := New(t.Context(), store, Config{
		MemoryBytes:      1 << 20,
		DiskPayloadBytes: int64(recordCount+1) * int64(len(encoded)),
		WriteQueue:       recordCount,
	}, backends)
	if err != nil {
		t.Fatal(err)
	}
	targetID := recordID("scope-bulk", ref)
	for index := range recordCount {
		id := fmt.Sprintf("bulk/%04d", index)
		if index == recordCount/2 {
			id = targetID
		}
		cache.enqueue(writeRequest{kind: writePut, id: id, value: encoded, created: int64(index + 1)})
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = cachebadger.New(cachebadger.WithPath(cachePath))
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := New(t.Context(), store, Config{
		MemoryBytes:      1 << 20,
		DiskPayloadBytes: int64(recordCount+1) * int64(len(encoded)),
		WriteQueue:       4,
	}, backends)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if got := len(reopened.disk); got != recordCount {
		t.Fatalf("reopened disk index entries = %d, want %d", got, recordCount)
	}
	if got := reopened.diskOrder.Len(); got != recordCount {
		t.Fatalf("reopened FIFO entries = %d, want %d", got, recordCount)
	}
	source := new(countingNodes)
	got, err := reopened.Wrap("scope-bulk", source).GetNode(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	assertCacheValues(t, got, values)
	if source.calls() != 0 {
		t.Fatalf("source GetNode calls after bulk restart = %d, want disk hit", source.calls())
	}
}

func TestDiskFIFOEvictionRefreshesUpdatedRecord(t *testing.T) {
	backends := cacheTestBackends(t)
	ref, values := cacheTestNode(t, backends, map[int]cid.Cid{29: cacheTestRoot(t, 0x93)})
	record, err := newNodeRecord(ref, values)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := encodeNodeRecord(record)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := New(t.Context(), memory.New(), Config{
		MemoryBytes:      1 << 20,
		DiskPayloadBytes: 10 * int64(len(encoded)),
		DiskEntries:      2,
		WriteQueue:       4,
	}, backends)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })

	cache.persist(writeRequest{kind: writePut, id: "a", value: encoded, created: 1})
	cache.persist(writeRequest{kind: writePut, id: "b", value: encoded, created: 2})
	cache.persist(writeRequest{kind: writePut, id: "a", value: encoded, created: 3})
	cache.persist(writeRequest{kind: writePut, id: "c", value: encoded, created: 4})
	if cache.disk["a"] == nil || cache.disk["c"] == nil || cache.disk["b"] != nil {
		t.Fatalf("FIFO contents after refresh+eviction = %#v, want a and c", cache.disk)
	}
	if cache.diskOrder.Len() != 2 {
		t.Fatalf("FIFO length = %d, want 2", cache.diskOrder.Len())
	}
	if front := cache.diskOrder.Front().Value.(*diskMeta).id; front != "a" {
		t.Fatalf("FIFO front = %q, want refreshed a", front)
	}
	if back := cache.diskOrder.Back().Value.(*diskMeta).id; back != "c" {
		t.Fatalf("FIFO back = %q, want c", back)
	}
}

func TestStartupIndexIsBoundedAndPrunesOldEntries(t *testing.T) {
	const (
		totalEntries    = 12
		retainedEntries = 3
		diskBudget      = int64(1 << 20)
	)
	store := memory.New()
	for index := range totalEntries {
		id := fmt.Sprintf("entry-%02d", index)
		if err := store.Put(t.Context(), dataKey(id), []byte{byte(index)}); err != nil {
			t.Fatal(err)
		}
		if err := store.Put(t.Context(), metaKey(id), encodeMeta(int64(index+1), 1)); err != nil {
			t.Fatal(err)
		}
	}
	oversizedID := "oversized-newest"
	if err := store.Put(t.Context(), dataKey(oversizedID), []byte("oversized")); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(t.Context(), metaKey(oversizedID), encodeMeta(totalEntries+1, diskBudget+1)); err != nil {
		t.Fatal(err)
	}

	cache, err := New(t.Context(), store, Config{
		MemoryBytes:      1 << 20,
		DiskPayloadBytes: diskBudget,
		DiskEntries:      retainedEntries,
		WriteQueue:       4,
	}, cacheTestBackends(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })

	if got := len(cache.disk); got != retainedEntries {
		t.Fatalf("startup disk index entries = %d, want %d", got, retainedEntries)
	}
	if got := cache.diskOrder.Len(); got != retainedEntries {
		t.Fatalf("startup FIFO entries = %d, want %d", got, retainedEntries)
	}
	if got := cache.diskPayloadBytes; got != retainedEntries {
		t.Fatalf("startup disk payload bytes = %d, want %d", got, retainedEntries)
	}
	for _, key := range [][]byte{dataKey(oversizedID), metaKey(oversizedID)} {
		_, err := store.Get(t.Context(), key)
		if !errors.Is(err, kvstore.ErrNotFound) {
			t.Fatalf("oversized key %q error = %v, want ErrNotFound", key, err)
		}
	}

	for index := range totalEntries {
		id := fmt.Sprintf("entry-%02d", index)
		wantRetained := index >= totalEntries-retainedEntries
		_, retained := cache.disk[id]
		if retained != wantRetained {
			t.Fatalf("disk index retention for %q = %t, want %t", id, retained, wantRetained)
		}
		for _, key := range [][]byte{dataKey(id), metaKey(id)} {
			_, err := store.Get(t.Context(), key)
			if wantRetained && err != nil {
				t.Fatalf("retained key %q: %v", key, err)
			}
			if !wantRetained && !errors.Is(err, kvstore.ErrNotFound) {
				t.Fatalf("pruned key %q error = %v, want ErrNotFound", key, err)
			}
		}
	}
	if front := cache.diskOrder.Front().Value.(*diskMeta).id; front != "entry-09" {
		t.Fatalf("startup FIFO front = %q, want entry-09", front)
	}
	if back := cache.diskOrder.Back().Value.(*diskMeta).id; back != "entry-11" {
		t.Fatalf("startup FIFO back = %q, want entry-11", back)
	}
}

func TestStartupPayloadEvictionUsesFIFOOrder(t *testing.T) {
	const diskBudget = int64(10)
	entries := []struct {
		id      string
		created int64
		size    int64
	}{
		{id: "a-middle", created: 2, size: 7},
		{id: "b-newest", created: 3, size: 6},
		{id: "c-oldest", created: 1, size: 4},
	}
	store := memory.New()
	for _, entry := range entries {
		if err := store.Put(t.Context(), dataKey(entry.id), make([]byte, entry.size)); err != nil {
			t.Fatal(err)
		}
		if err := store.Put(t.Context(), metaKey(entry.id), encodeMeta(entry.created, entry.size)); err != nil {
			t.Fatal(err)
		}
	}

	cache, err := New(t.Context(), store, Config{
		MemoryBytes:      1 << 20,
		DiskPayloadBytes: diskBudget,
		DiskEntries:      len(entries),
		WriteQueue:       4,
	}, cacheTestBackends(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })

	if got := len(cache.disk); got != 1 {
		t.Fatalf("startup disk index entries = %d, want 1", got)
	}
	if got := cache.diskPayloadBytes; got != entries[1].size {
		t.Fatalf("startup disk payload bytes = %d, want %d", got, entries[1].size)
	}
	if front := cache.diskOrder.Front().Value.(*diskMeta).id; front != entries[1].id {
		t.Fatalf("startup FIFO entry = %q, want %q", front, entries[1].id)
	}
	for _, entry := range entries {
		_, retained := cache.disk[entry.id]
		wantRetained := entry.id == entries[1].id
		if retained != wantRetained {
			t.Fatalf("disk index retention for %q = %t, want %t", entry.id, retained, wantRetained)
		}
		for _, key := range [][]byte{dataKey(entry.id), metaKey(entry.id)} {
			_, err := store.Get(t.Context(), key)
			if wantRetained && err != nil {
				t.Fatalf("retained key %q: %v", key, err)
			}
			if !wantRetained && !errors.Is(err, kvstore.ErrNotFound) {
				t.Fatalf("pruned key %q error = %v, want ErrNotFound", key, err)
			}
		}
	}
}

func TestDiskEntriesAboveHardCapAreClamped(t *testing.T) {
	cache, err := New(t.Context(), memory.New(), Config{
		MemoryBytes:      1 << 20,
		DiskPayloadBytes: 1 << 20,
		DiskEntries:      defaultDiskEntries + 1,
		WriteQueue:       4,
	}, cacheTestBackends(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	if got := cache.maxDiskEntries; got != defaultDiskEntries {
		t.Fatalf("maximum disk entries = %d, want hard cap %d", got, defaultDiskEntries)
	}
}
