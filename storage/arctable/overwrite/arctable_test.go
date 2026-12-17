package overwrite

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/dewebprotocol/malt-client/storage/arctable/bloom"
	"github.com/dewebprotocol/malt-client/storage/arctable/keyspace"
	"github.com/dewebprotocol/malt-client/storage/kv"
	kvstore_memory "github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

var errOverwriteSnapshotWorkExhausted = errors.New("overwrite snapshot work exhausted")

type overwriteSnapshotWorkBudget struct {
	remaining uint64
	spent     uint64
}

func (b *overwriteSnapshotWorkBudget) Spend(work uint64) error {
	if work > b.remaining {
		return errOverwriteSnapshotWorkExhausted
	}
	b.remaining -= work
	b.spent += work
	return nil
}

func newTestCID(data []byte) cid.Cid {
	mhash, err := mh.Sum(data, mh.SHA2_256, -1)
	if err != nil {
		panic(err)
	}
	return cid.NewCidV1(cid.Raw, mhash)
}

func testPathSlice(paths []string) []arcset.Path {
	out := make([]arcset.Path, len(paths))
	for i, path := range paths {
		out[i] = arcset.CanonicalizePath(path)
	}
	return out
}

type selectivePutErrorKV struct {
	kvstore.KVStore
	failKey string
	err     error
}

func (kv *selectivePutErrorKV) Put(ctx context.Context, key, value []byte) error {
	if string(key) == kv.failKey {
		return kv.err
	}
	return kv.KVStore.Put(ctx, key, value)
}

// === ArcTable Tests ===

func TestArcTableNew(t *testing.T) {
	kv := kvstore_memory.New()

	// Valid creation
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}
	if arctable == nil {
		t.Error("arctable should not be nil")
	}

	// Nil KVStore
	_, err = NewArcTable()
	if err == nil {
		t.Error("expected error for nil KVStore")
	}
}

func TestSortedArcPathsIsCanonical(t *testing.T) {
	paths := sortedArcPaths(map[arcset.Path]cid.Cid{
		arcset.CanonicalizePath("z/last"):   cid.Undef,
		arcset.CanonicalizePath("a/first"):  cid.Undef,
		arcset.CanonicalizePath("m/middle"): cid.Undef,
	})
	got := make([]string, len(paths))
	for index, path := range paths {
		got[index] = path.String()
	}
	want := []string{"a/first", "m/middle", "z/last"}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("sorted paths = %v, want %v", got, want)
		}
	}
}

func TestArcTableUpdateAndGet(t *testing.T) {
	kv := kvstore_memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "mygraph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))

	// First update (no old root)
	arcs1 := map[string]cid.Cid{
		"a": target1,
		"b": target2,
	}
	err = arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, arcs1))
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	// Get via root1
	got, err := arctable.Get(ctx, namespace, root1, arcset.CanonicalizePath("a"))
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if !got.Equals(target1) {
		t.Error("wrong value for 'a'")
	}

	got, err = arctable.Get(ctx, namespace, root1, arcset.CanonicalizePath("b"))
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if !got.Equals(target2) {
		t.Error("wrong value for 'b'")
	}

	// Update with new root (overwrites 'a', adds 'c')
	target3 := newTestCID([]byte("target3"))
	arcs2 := map[string]cid.Cid{
		"a": target3, // overwrite
		"c": target3, // new
	}
	err = arctable.Update(ctx, namespace, root2, root1, testArcSet(t, arcs2))
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	// Get via root2 should work
	got, err = arctable.Get(ctx, namespace, root2, arcset.CanonicalizePath("a"))
	if err != nil {
		t.Fatalf("Get via root2 failed: %v", err)
	}
	if !got.Equals(target3) {
		t.Error("wrong value for 'a' via root2")
	}

	got, err = arctable.Get(ctx, namespace, root2, arcset.CanonicalizePath("b"))
	if err != nil {
		t.Fatalf("Get b via root2 failed: %v", err)
	}
	if !got.Equals(target2) {
		t.Error("'b' should still be target2")
	}

	got, err = arctable.Get(ctx, namespace, root2, arcset.CanonicalizePath("c"))
	if err != nil {
		t.Fatalf("Get c via root2 failed: %v", err)
	}
	if !got.Equals(target3) {
		t.Error("wrong value for 'c' via root2")
	}

	// Old root1 should no longer work
	_, err = arctable.Get(ctx, namespace, root1, arcset.CanonicalizePath("a"))
	if err == nil {
		t.Error("old root should no longer work after update")
	}
}

func TestArcTableUpdateRootMetadataTransitions(t *testing.T) {
	store := kvstore_memory.New()
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	namespace := "root-metadata-transitions"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	initialPath := arcset.CanonicalizePath("initial")
	rootlessPath := arcset.CanonicalizePath("internal/rootless")
	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))

	// A defined new root establishes the namespace root, regardless of whether
	// the update has an old root.
	if err := table.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{
		initialPath.String(): target1,
	})); err != nil {
		t.Fatalf("establish root1: %v", err)
	}

	// Rootless internal-node persistence must not clear the established root.
	if err := table.Update(ctx, namespace, cid.Undef, cid.Undef, testArcSet(t, map[string]cid.Cid{
		rootlessPath.String(): target2,
	})); err != nil {
		t.Fatalf("rootless update: %v", err)
	}
	got, err := table.Get(ctx, namespace, root1, rootlessPath)
	if err != nil {
		t.Fatalf("get rootless arc through root1: %v", err)
	}
	if !got.Equals(target2) {
		t.Fatalf("rootless arc = %s, want %s", got, target2)
	}

	if err := table.Update(ctx, namespace, root2, root1, arcset.NewSet()); err != nil {
		t.Fatalf("replace root1 with root2: %v", err)
	}
	if _, err := table.Get(ctx, namespace, root1, initialPath); !errors.Is(err, arcset.ErrNotFound) {
		t.Fatalf("get through replaced root1 error = %v, want %v", err, arcset.ErrNotFound)
	}
	if _, err := table.Get(ctx, namespace, root2, initialPath); err != nil {
		t.Fatalf("get through root2: %v", err)
	}

	// An undefined new root clears metadata only when the caller supplies the
	// defined root being retired.
	if err := table.Update(ctx, namespace, cid.Undef, root2, arcset.NewSet()); err != nil {
		t.Fatalf("clear root2: %v", err)
	}
	if _, err := table.Get(ctx, namespace, root2, initialPath); !errors.Is(err, arcset.ErrNotFound) {
		t.Fatalf("get through cleared root2 error = %v, want %v", err, arcset.ErrNotFound)
	}
	hasCurrentRoot, err := store.Has(ctx, keyspace.OverwriteCurrentRootKey(namespace))
	if err != nil {
		t.Fatal(err)
	}
	if hasCurrentRoot {
		t.Fatal("current-root metadata remains after explicit clear")
	}
}

func TestArcTableGetWithoutRoot(t *testing.T) {
	kv := kvstore_memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "test-namespace"
	root := newTestCID([]byte("root"))
	target := newTestCID([]byte("target"))

	// Store arc
	arctable.Update(ctx, namespace, root, cid.Undef, testArcSet(t, map[string]cid.Cid{"a": target}))

	// Get with root validation
	got, err := arctable.Get(ctx, namespace, root, arcset.CanonicalizePath("a"))
	if err != nil {
		t.Fatalf("Get with root failed: %v", err)
	}
	if !got.Equals(target) {
		t.Error("wrong value")
	}

	// Get without root validation (root = cid.Undef)
	got, err = arctable.Get(ctx, namespace, cid.Undef, arcset.CanonicalizePath("a"))
	if err != nil {
		t.Fatalf("Get without root failed: %v", err)
	}
	if !got.Equals(target) {
		t.Error("wrong value without root")
	}
}

func TestArcTableDeleteViaUpdate(t *testing.T) {
	kv := kvstore_memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "delete-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	target := newTestCID([]byte("target"))

	// Setup
	arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target,
		"b": target,
	}))

	// Delete 'a' using cid.Undef
	err = arctable.Update(ctx, namespace, root2, root1, testArcSet(t, map[string]cid.Cid{
		"a": cid.Undef, // delete
	}))
	if err != nil {
		t.Fatalf("Update with delete failed: %v", err)
	}

	// 'a' should be gone
	_, err = arctable.Get(ctx, namespace, root2, arcset.CanonicalizePath("a"))
	if err == nil {
		t.Error("'a' should be deleted")
	}

	// 'b' should still exist
	got, err := arctable.Get(ctx, namespace, root2, arcset.CanonicalizePath("b"))
	if err != nil {
		t.Fatalf("Get b failed: %v", err)
	}
	if !got.Equals(target) {
		t.Error("'b' should still exist")
	}
}

func TestArcTableSnapshot(t *testing.T) {
	kv := kvstore_memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "snapshot-graph"
	root := newTestCID([]byte("root"))
	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))

	arctable.Update(ctx, namespace, root, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target1,
		"b": target2,
	}))

	snapshot, err := arctable.Snapshot(ctx, namespace, root)
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	got, ok := snapshot.Get(arcset.CanonicalizePath("a"))
	if !ok {
		t.Error("expected to find 'a'")
	}
	if !got.Equals(target1) {
		t.Error("wrong value from snapshot")
	}

	if snapshot.Len() != 2 {
		t.Errorf("expected Len 2, got %d", snapshot.Len())
	}

	// Snapshot with invalid root should return empty snapshot
	invalidRoot := newTestCID([]byte("invalid"))
	emptySnapshot, err := arctable.Snapshot(ctx, namespace, invalidRoot)
	if err != nil {
		t.Fatalf("Snapshot with invalid root should not error: %v", err)
	}
	if emptySnapshot.Len() != 0 {
		t.Error("invalid root should return empty snapshot")
	}
}

func TestSnapshotWithWorkBudgetStopsEagerPhysicalIndexScan(t *testing.T) {
	store := kvstore_memory.New()
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}
	const namespace = "budgeted-overwrite-snapshot"
	root := newTestCID([]byte("budgeted-overwrite-root"))
	target := newTestCID([]byte("budgeted-overwrite-target"))
	if err := table.Update(
		t.Context(),
		namespace,
		root,
		cid.Undef,
		testArcSet(t, map[string]cid.Cid{"visible": target}),
	); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 4; index++ {
		key := []byte(fmt.Sprintf("unrelated-physical-key-%d", index))
		if err := store.Put(t.Context(), key, []byte("value")); err != nil {
			t.Fatal(err)
		}
	}

	snapshot, err := table.Snapshot(t.Context(), namespace, root)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Len() != 1 {
		t.Fatalf("ordinary snapshot length = %d, want 1", snapshot.Len())
	}
	if _, err := table.SnapshotWithWorkBudget(t.Context(), namespace, root, nil); err == nil {
		t.Fatal("budgeted snapshot accepted a nil work budget")
	}

	budget := &overwriteSnapshotWorkBudget{remaining: 2}
	snapshot, err = table.SnapshotWithWorkBudget(t.Context(), namespace, root, budget)
	if !errors.Is(err, errOverwriteSnapshotWorkExhausted) {
		t.Fatalf("budgeted snapshot error = %v", err)
	}
	if snapshot != nil {
		t.Fatalf("budgeted snapshot = %#v, want nil", snapshot)
	}
	if budget.spent != 2 {
		t.Fatalf("physical read work = %d, want 2", budget.spent)
	}
}

func TestArcTableIterate(t *testing.T) {
	kv := kvstore_memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "iterate-graph"
	root := newTestCID([]byte("root"))
	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))

	arctable.Update(ctx, namespace, root, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target1,
		"b": target2,
	}))

	iter := arctable.Iterate(ctx, namespace, root)
	defer iter.Close()

	count := 0
	for {
		_, _, ok := iter.Next()
		if !ok {
			break
		}
		count++
	}

	if count != 2 {
		t.Errorf("expected 2 arcs, got %d", count)
	}
}

func TestArcTableMultipleNamespaces(t *testing.T) {
	kv := kvstore_memory.New() // Shared KVStore

	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))

	// Same path, different namespaces
	arctable.Update(ctx, "namespace1", root1, cid.Undef, testArcSet(t, map[string]cid.Cid{"key": target1}))
	arctable.Update(ctx, "namespace2", root2, cid.Undef, testArcSet(t, map[string]cid.Cid{"key": target2}))

	// Should be independent
	got1, _ := arctable.Get(ctx, "namespace1", root1, arcset.CanonicalizePath("key"))
	got2, _ := arctable.Get(ctx, "namespace2", root2, arcset.CanonicalizePath("key"))

	if got1.Equals(got2) {
		t.Error("different namespaces should have independent values")
	}

	if !got1.Equals(target1) {
		t.Error("namespace1 should have target1")
	}

	if !got2.Equals(target2) {
		t.Error("namespace2 should have target2")
	}

	// Snapshot should be per-namespace
	snapshot1, err := arctable.Snapshot(ctx, "namespace1", root1)
	if err != nil {
		t.Fatalf("Snapshot namespace1 failed: %v", err)
	}
	if snapshot1.Len() != 1 {
		t.Error("namespace1.Snapshot.Len should be 1")
	}
	snapshot2, err := arctable.Snapshot(ctx, "namespace2", root2)
	if err != nil {
		t.Fatalf("Snapshot namespace2 failed: %v", err)
	}
	if snapshot2.Len() != 1 {
		t.Error("namespace2.Snapshot.Len should be 1")
	}

	wrongRootSnapshot, err := arctable.Snapshot(ctx, "namespace1", root2)
	if err != nil {
		t.Fatalf("Snapshot namespace1 with namespace2 root failed: %v", err)
	}
	if wrongRootSnapshot.Len() != 0 {
		t.Fatalf("cross-namespace root snapshot contained %d arcs, want 0", wrongRootSnapshot.Len())
	}

	iter := arctable.Iterate(ctx, "namespace1", root1)
	defer iter.Close()
	path, target, ok := iter.Next()
	if !ok || path != "key" || !target.Equals(target1) {
		t.Fatalf("namespace1 iterator = (%q, %s, %v), want key, target1, true", path, target, ok)
	}
	if _, _, ok := iter.Next(); ok {
		t.Fatal("namespace1 iterator leaked an arc from another namespace")
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("namespace1 iterator error: %v", err)
	}
}

func TestArcTableSameRootIsIndependentAcrossNamespaces(t *testing.T) {
	store := kvstore_memory.New()
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}

	root := newTestCID([]byte("shared-root"))
	target1 := newTestCID([]byte("shared-root-target-1"))
	target2 := newTestCID([]byte("shared-root-target-2"))
	if err := table.Update(t.Context(), "namespace:one", root, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"path": target1,
	})); err != nil {
		t.Fatal(err)
	}
	if err := table.Update(t.Context(), "namespace", root, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"one:path": target2,
	})); err != nil {
		t.Fatal(err)
	}

	got1, err := table.Get(t.Context(), "namespace:one", root, "path")
	if err != nil || !got1.Equals(target1) {
		t.Fatalf("namespace:one/path = %s, %v; want %s", got1, err, target1)
	}
	got2, err := table.Get(t.Context(), "namespace", root, "one:path")
	if err != nil || !got2.Equals(target2) {
		t.Fatalf("namespace/one:path = %s, %v; want %s", got2, err, target2)
	}
}

func TestArcTableScansReportOutOfRangeKeys(t *testing.T) {
	target := newTestCID([]byte("target"))
	store := &iteratorOverrideKV{
		KVStore: kvstore_memory.New(),
		newIterator: func() kvstore.Iterator {
			return &singleKVIterator{key: []byte("other:key"), value: target.Bytes()}
		},
	}
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := table.Snapshot(t.Context(), "namespace", cid.Undef); !errors.Is(err, kvstore.ErrIteratorOutOfRange) {
		t.Fatalf("Snapshot error = %v, want ErrIteratorOutOfRange", err)
	}
	iter := table.Iterate(t.Context(), "namespace", cid.Undef)
	defer iter.Close()
	if _, _, ok := iter.Next(); ok {
		t.Fatal("Iterate returned an out-of-range key")
	}
	if !errors.Is(iter.Err(), kvstore.ErrIteratorOutOfRange) {
		t.Fatalf("Iterate error = %v, want ErrIteratorOutOfRange", iter.Err())
	}
}

type iteratorOverrideKV struct {
	kvstore.KVStore
	newIterator func() kvstore.Iterator
}

func (kv *iteratorOverrideKV) NewIterator(context.Context, []byte, []byte) kvstore.Iterator {
	return kv.newIterator()
}

type singleKVIterator struct {
	key, value []byte
	done       bool
}

func (it *singleKVIterator) Next() bool {
	if it.done {
		return false
	}
	it.done = true
	return true
}

func (it *singleKVIterator) Key() []byte   { return it.key }
func (it *singleKVIterator) Value() []byte { return it.value }
func (it *singleKVIterator) Err() error    { return nil }
func (it *singleKVIterator) Close()        {}

type rootLookupErrorKV struct {
	kvstore.KVStore
	err error
}

func (kv *rootLookupErrorKV) Get(context.Context, []byte) ([]byte, error) {
	return nil, kv.err
}

func TestArcTableScansHandleRootLookupErrors(t *testing.T) {
	root := newTestCID([]byte("root-lookup-error"))
	backendErr := errors.New("injected root lookup failure")

	for _, test := range []struct {
		name      string
		err       error
		wantError error
	}{
		{name: "backend error", err: backendErr, wantError: backendErr},
		{name: "wrapped not found", err: fmt.Errorf("wrapped: %w", kvstore.ErrNotFound)},
	} {
		t.Run(test.name, func(t *testing.T) {
			table, err := NewArcTable(WithKVStore(&rootLookupErrorKV{
				KVStore: kvstore_memory.New(),
				err:     test.err,
			}))
			if err != nil {
				t.Fatal(err)
			}

			snapshot, err := table.Snapshot(t.Context(), "namespace", root)
			if test.wantError != nil {
				if snapshot != nil || !errors.Is(err, test.wantError) {
					t.Fatalf("Snapshot root lookup failure = %v, %v; want nil and %v", snapshot, err, test.wantError)
				}
			} else {
				if err != nil || snapshot == nil || snapshot.Len() != 0 {
					t.Fatalf("Snapshot missing root = %v, %v; want empty snapshot", snapshot, err)
				}
			}

			iter := table.Iterate(t.Context(), "namespace", root)
			defer iter.Close()
			if _, _, ok := iter.Next(); ok {
				t.Fatal("Iterate returned an arc after root lookup failure")
			}
			if !errors.Is(iter.Err(), test.wantError) {
				t.Fatalf("Iterate root lookup failure = %v; want %v", iter.Err(), test.wantError)
			}
			if _, _, ok := iter.Next(); ok || !errors.Is(iter.Err(), test.wantError) {
				t.Fatalf("Iterate root lookup result was not sticky: ok=%v err=%v", ok, iter.Err())
			}
		})
	}
}

func TestArcTableBatchGet(t *testing.T) {
	kv := kvstore_memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "batchget-graph"
	root := newTestCID([]byte("root"))
	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))
	target3 := newTestCID([]byte("target3"))

	// Setup arcs
	arctable.Update(ctx, namespace, root, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target1,
		"b": target2,
		"c": target3,
	}))

	// Test: all paths found
	results, err := arctable.BatchGet(ctx, namespace, root, testPathSlice([]string{"a", "b", "c"}))
	if err != nil {
		t.Fatalf("BatchGet failed: %v", err)
	}
	if len(results) != 3 {
		t.Errorf("expected 3 results, got %d", len(results))
	}
	if !results["a"].Equals(target1) {
		t.Error("wrong value for 'a'")
	}
	if !results["b"].Equals(target2) {
		t.Error("wrong value for 'b'")
	}
	if !results["c"].Equals(target3) {
		t.Error("wrong value for 'c'")
	}

	// Test: some paths not found
	results, err = arctable.BatchGet(ctx, namespace, root, testPathSlice([]string{"a", "notexist", "b"}))
	if err != nil {
		t.Fatalf("BatchGet with missing paths failed: %v", err)
	}
	if len(results) != 2 {
		t.Errorf("expected 2 results (missing path omitted), got %d", len(results))
	}
	if results["notexist"] != cid.Undef {
		t.Error("missing path should not be in results")
	}

	// Test: empty paths
	results, err = arctable.BatchGet(ctx, namespace, root, testPathSlice([]string{}))
	if err != nil {
		t.Fatalf("BatchGet with empty paths failed: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results for empty paths, got %d", len(results))
	}

	// Test: all paths not found
	results, err = arctable.BatchGet(ctx, namespace, root, testPathSlice([]string{"x", "y", "z"}))
	if err != nil {
		t.Fatalf("BatchGet with all missing paths failed: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results, got %d", len(results))
	}

	// Test: without root validation
	results, err = arctable.BatchGet(ctx, namespace, cid.Undef, testPathSlice([]string{"a", "b"}))
	if err != nil {
		t.Fatalf("BatchGet without root failed: %v", err)
	}
	if len(results) != 2 {
		t.Errorf("expected 2 results without root, got %d", len(results))
	}

	// Test: invalid root
	invalidRoot := newTestCID([]byte("invalid"))
	results, err = arctable.BatchGet(ctx, namespace, invalidRoot, testPathSlice([]string{"a", "b"}))
	if err == nil {
		t.Error("expected error for invalid root")
	}
}

func TestArcTableBatchGetAfterUpdate(t *testing.T) {
	kv := kvstore_memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "batchget-update-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))
	target3 := newTestCID([]byte("target3"))

	// First version
	arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target1,
		"b": target2,
	}))

	// Second version (overwrites 'a', adds 'c')
	arctable.Update(ctx, namespace, root2, root1, testArcSet(t, map[string]cid.Cid{
		"a": target3,
		"c": target3,
	}))

	// BatchGet with root2 should see updated values
	results, err := arctable.BatchGet(ctx, namespace, root2, testPathSlice([]string{"a", "b", "c"}))
	if err != nil {
		t.Fatalf("BatchGet root2 failed: %v", err)
	}
	if len(results) != 3 {
		t.Errorf("expected 3 results, got %d", len(results))
	}
	if !results["a"].Equals(target3) {
		t.Error("'a' should be target3 (overwritten)")
	}
	if !results["b"].Equals(target2) {
		t.Error("'b' should still be target2")
	}
	if !results["c"].Equals(target3) {
		t.Error("'c' should be target3 (new)")
	}

	// BatchGet with old root1 should fail
	results, err = arctable.BatchGet(ctx, namespace, root1, testPathSlice([]string{"a"}))
	if err == nil {
		t.Error("old root should not work after update")
	}
}

func TestArcTableBatchGetAfterDelete(t *testing.T) {
	kv := kvstore_memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "batchget-delete-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	target := newTestCID([]byte("target"))

	// Setup
	arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target,
		"b": target,
		"c": target,
	}))

	// Delete 'a' and 'b'
	arctable.Update(ctx, namespace, root2, root1, testArcSet(t, map[string]cid.Cid{
		"a": cid.Undef,
		"b": cid.Undef,
	}))

	// BatchGet should only return 'c'
	results, err := arctable.BatchGet(ctx, namespace, root2, testPathSlice([]string{"a", "b", "c"}))
	if err != nil {
		t.Fatalf("BatchGet after delete failed: %v", err)
	}
	if len(results) != 1 {
		t.Errorf("expected 1 result (a and b deleted), got %d", len(results))
	}
	if !results["c"].Equals(target) {
		t.Error("'c' should still exist")
	}
}

func TestArcTableBatchUpdate(t *testing.T) {
	kv := kvstore_memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "batch-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))

	// Large batch
	arcs1 := make(map[string]cid.Cid)
	for i := 0; i < 100; i++ {
		path := fmt.Sprintf("arc%d", i)
		arcs1[path] = newTestCID([]byte(path))
	}

	err = arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, arcs1))
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	snapshot1, err := arctable.Snapshot(ctx, namespace, root1)
	if err != nil {
		t.Fatalf("Snapshot root1 failed: %v", err)
	}
	if snapshot1.Len() != 100 {
		t.Errorf("expected 100 arcs, got %d", snapshot1.Len())
	}

	// Second batch (partial overwrite)
	arcs2 := make(map[string]cid.Cid)
	for i := 50; i < 150; i++ {
		path := fmt.Sprintf("arc%d", i)
		arcs2[path] = newTestCID([]byte("new_" + path))
	}

	err = arctable.Update(ctx, namespace, root2, root1, testArcSet(t, arcs2))
	if err != nil {
		t.Fatalf("Update 2 failed: %v", err)
	}

	// Should have 150 arcs (0-149)
	snapshot2, err := arctable.Snapshot(ctx, namespace, root2)
	if err != nil {
		t.Fatalf("Snapshot root2 failed: %v", err)
	}
	if snapshot2.Len() != 150 {
		t.Errorf("expected 150 arcs after second update, got %d", snapshot2.Len())
	}

	// Verify old root doesn't work
	_, err = arctable.Get(ctx, namespace, root1, arcset.CanonicalizePath("arc0"))
	if err == nil {
		t.Error("old root should not work")
	}

	// Verify new root works
	got, err := arctable.Get(ctx, namespace, root2, arcset.CanonicalizePath("arc0"))
	if err != nil {
		t.Fatalf("Get arc0 via root2 failed: %v", err)
	}
	// arc0 should still have original value (not in arcs2)
	if !got.Equals(arcs1["arc0"]) {
		t.Error("arc0 should have original value")
	}

	// arc50 should have new value
	got, err = arctable.Get(ctx, namespace, root2, arcset.CanonicalizePath("arc50"))
	if err != nil {
		t.Fatalf("Get arc50 via root2 failed: %v", err)
	}
	if !got.Equals(arcs2["arc50"]) {
		t.Error("arc50 should have new value")
	}
}

// === Bloom Filter Tests ===

func TestArcTableWithBloomCache(t *testing.T) {
	kv := kvstore_memory.New()
	bc := bloom.NewBloomCache(kv, 100)
	arctable, err := NewArcTable(WithKVStore(kv), WithBloomCache(bc))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "bloom-graph"
	root := newTestCID([]byte("root"))
	target := newTestCID([]byte("target"))

	// Create namespace
	err = arctable.CreateNamespace(ctx, namespace, &bloom.NamespaceConfig{
		ExpectedItems:     1000,
		FalsePositiveRate: 0.01,
	})
	if err != nil {
		t.Fatalf("CreateNamespace failed: %v", err)
	}

	// Add arc
	arctable.Update(ctx, namespace, root, cid.Undef, testArcSet(t, map[string]cid.Cid{"path/a": target}))

	// MightContain should return true for existing path
	if !arctable.MightContain(ctx, namespace, arcset.CanonicalizePath("path/a")) {
		t.Error("MightContain should return true for existing path")
	}

	// MightContain may return true or false for non-existing path
	// (bloom filter allows false positives)
	_ = arctable.MightContain(ctx, namespace, arcset.CanonicalizePath("nonexistent/path"))
}

func TestArcTableBloomPersistenceFailurePreventsCommit(t *testing.T) {
	store := kvstore_memory.New()
	backendErr := errors.New("injected Bloom persistence failure")
	failingStore := &selectivePutErrorKV{KVStore: store, err: backendErr}
	cache := bloom.NewBloomCache(failingStore, 10)
	table, err := NewArcTable(WithKVStore(failingStore), WithBloomCache(cache))
	if err != nil {
		t.Fatal(err)
	}
	namespace := "bloom-failure"
	if err := table.CreateNamespace(t.Context(), namespace, nil); err != nil {
		t.Fatal(err)
	}
	failingStore.failKey = string(keyspace.BloomFilterKey(namespace))

	root := newTestCID([]byte("bloom-failure-root"))
	path := arcset.CanonicalizePath("path")
	err = table.Update(t.Context(), namespace, root, cid.Undef, testArcSet(t, map[string]cid.Cid{
		path.String(): newTestCID([]byte("bloom-failure-target")),
	}))
	if !errors.Is(err, backendErr) {
		t.Fatalf("Update error = %v, want Bloom persistence failure", err)
	}
	for _, key := range [][]byte{
		keyspace.OverwriteCurrentRootKey(namespace),
		keyspace.OverwriteArcKey(namespace, path),
	} {
		has, err := store.Has(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		if has {
			t.Fatalf("ArcTable batch committed key %x after Bloom persistence failure", key)
		}
	}
}

func TestArcTableMightContainBatch(t *testing.T) {
	kv := kvstore_memory.New()
	bc := bloom.NewBloomCache(kv, 100)
	arctable, _ := NewArcTable(WithKVStore(kv), WithBloomCache(bc))

	ctx := context.Background()
	namespace := "batch-bloom-graph"
	root := newTestCID([]byte("root"))
	target := newTestCID([]byte("target"))

	// Create namespace
	arctable.CreateNamespace(ctx, namespace, nil)

	// Add arcs
	paths := []string{"a", "b", "c"}
	arcs := make(map[string]cid.Cid)
	for _, p := range paths {
		arcs[p] = target
	}
	arctable.Update(ctx, namespace, root, cid.Undef, testArcSet(t, arcs))

	// Batch check
	results := arctable.MightContainBatch(ctx, namespace, testPathSlice([]string{"a", "b", "c", "nonexistent"}))
	if len(results) != 4 {
		t.Errorf("expected 4 results, got %d", len(results))
	}

	// Existing paths should return true
	for _, p := range paths {
		if !results[arcset.CanonicalizePath(p)] {
			t.Errorf("expected true for %s", p)
		}
	}
}

func TestArcTableBloomFilterOptimization(t *testing.T) {
	// Test that bloom filter actually skips kvstore lookup for non-existent paths
	kv := kvstore_memory.New()
	bc := bloom.NewBloomCache(kv, 100)
	arctable, _ := NewArcTable(WithKVStore(kv), WithBloomCache(bc))

	ctx := context.Background()
	namespace := "optimized-graph"
	root := newTestCID([]byte("root"))
	target := newTestCID([]byte("target"))

	// Create namespace
	arctable.CreateNamespace(ctx, namespace, nil)

	// Add arcs
	arctable.Update(ctx, namespace, root, cid.Undef, testArcSet(t, map[string]cid.Cid{"existing": target}))

	// Get for existing path should work
	got, err := arctable.Get(ctx, namespace, root, arcset.CanonicalizePath("existing"))
	if err != nil {
		t.Fatalf("Get existing failed: %v", err)
	}
	if !got.Equals(target) {
		t.Error("wrong value")
	}

	// Get for path that definitely doesn't exist (bloom says no)
	// should return ErrNotFound without kvstore lookup
	_, err = arctable.Get(ctx, namespace, root, arcset.CanonicalizePath("definitely-not-exist"))
	if err == nil {
		t.Error("expected error for non-existent path")
	}
}

func TestArcTableWithoutBloomCache(t *testing.T) {
	kv := kvstore_memory.New()
	arctable, _ := NewArcTable(WithKVStore(kv))

	ctx := context.Background()
	namespace := "no-bloom-graph"
	root := newTestCID([]byte("root"))
	target := newTestCID([]byte("target"))

	// Add arc
	arctable.Update(ctx, namespace, root, cid.Undef, testArcSet(t, map[string]cid.Cid{"a": target}))

	// CreateNamespace should fail (no bloom cache)
	err := arctable.CreateNamespace(ctx, namespace, nil)
	if err == nil {
		t.Error("CreateNamespace should fail without bloom cache")
	}

	// MightContain should return true (bloom disabled)
	if !arctable.MightContain(ctx, namespace, arcset.CanonicalizePath("any-path")) {
		t.Error("MightContain should return true when bloom disabled")
	}

	// MightContainBatch should return all true
	results := arctable.MightContainBatch(ctx, namespace, testPathSlice([]string{"a", "b", "c"}))
	for p, v := range results {
		if !v {
			t.Errorf("expected true for %s when bloom disabled", p)
		}
	}
}

// === Benchmarks ===

func BenchmarkOverwriteArcTableGet(b *testing.B) {
	kv := kvstore_memory.New()
	arctable, _ := NewArcTable(WithKVStore(kv))
	ctx := context.Background()
	namespace := "bench-graph"
	root := newTestCID([]byte("root"))

	// Setup: create arcs
	arcCounts := []int{10, 100, 1000}
	for _, count := range arcCounts {
		b.Run(fmt.Sprintf("arcs_%d", count), func(b *testing.B) {
			arcs := make(map[string]cid.Cid)
			for i := 0; i < count; i++ {
				path := fmt.Sprintf("arc%d", i)
				arcs[path] = newTestCID([]byte(path))
			}
			arctable.Update(ctx, namespace, root, cid.Undef, testArcSet(b, arcs))

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				path := fmt.Sprintf("arc%d", i%count)
				arctable.Get(ctx, namespace, root, arcset.CanonicalizePath(path))
			}
		})
	}
}

func BenchmarkOverwriteArcTableUpdate(b *testing.B) {
	kv := kvstore_memory.New()
	arctable, _ := NewArcTable(WithKVStore(kv))
	ctx := context.Background()
	namespace := "bench-graph"

	batchSizes := []int{1, 10, 100, 1000}
	for _, size := range batchSizes {
		b.Run(fmt.Sprintf("batch_%d", size), func(b *testing.B) {
			arcs := make(map[string]cid.Cid)
			for i := 0; i < size; i++ {
				path := fmt.Sprintf("arc%d", i)
				arcs[path] = newTestCID([]byte(path))
			}

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				root := newTestCID([]byte(fmt.Sprintf("root%d", i)))
				arctable.Update(ctx, namespace, root, cid.Undef, testArcSet(b, arcs))
			}
		})
	}
}

func BenchmarkOverwriteArcTableSnapshot(b *testing.B) {
	kv := kvstore_memory.New()
	arctable, _ := NewArcTable(WithKVStore(kv))
	ctx := context.Background()
	namespace := "bench-graph"
	root := newTestCID([]byte("root"))

	arcCounts := []int{10, 100, 1000}
	for _, count := range arcCounts {
		b.Run(fmt.Sprintf("arcs_%d", count), func(b *testing.B) {
			arcs := make(map[string]cid.Cid)
			for i := 0; i < count; i++ {
				path := fmt.Sprintf("arc%d", i)
				arcs[path] = newTestCID([]byte(path))
			}
			arctable.Update(ctx, namespace, root, cid.Undef, testArcSet(b, arcs))

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				snapshot, _ := arctable.Snapshot(ctx, namespace, root)
				snapshot.Get(arcset.CanonicalizePath("arc0"))
			}
		})
	}
}

func BenchmarkOverwriteArcTableIterate(b *testing.B) {
	kv := kvstore_memory.New()
	arctable, _ := NewArcTable(WithKVStore(kv))
	ctx := context.Background()
	namespace := "bench-graph"
	root := newTestCID([]byte("root"))

	arcCounts := []int{10, 100, 1000}
	for _, count := range arcCounts {
		b.Run(fmt.Sprintf("arcs_%d", count), func(b *testing.B) {
			arcs := make(map[string]cid.Cid)
			for i := 0; i < count; i++ {
				path := fmt.Sprintf("arc%d", i)
				arcs[path] = newTestCID([]byte(path))
			}
			arctable.Update(ctx, namespace, root, cid.Undef, testArcSet(b, arcs))

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				iter := arctable.Iterate(ctx, namespace, root)
				for {
					_, _, ok := iter.Next()
					if !ok {
						break
					}
				}
				iter.Close()
			}
		})
	}
}
