package versioned

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/storage/arctable/bloom"
	"github.com/dewebprotocol/malt-client/storage/arctable/keyspace"
	"github.com/dewebprotocol/malt-client/storage/arctable/lineage"
	"github.com/dewebprotocol/malt-client/storage/kv"
	kvbadger "github.com/dewebprotocol/malt-client/storage/kv/badger"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

var errSnapshotWorkExhausted = errors.New("snapshot work exhausted")

type snapshotWorkBudget struct {
	remaining uint64
	spent     uint64
}

func (b *snapshotWorkBudget) Spend(work uint64) error {
	if work > b.remaining {
		return errSnapshotWorkExhausted
	}
	b.remaining -= work
	b.spent += work
	return nil
}

type getErrorKV struct {
	kvstore.KVStore
	failKey string
	err     error
}

type blockingMaterializationKV struct {
	kvstore.KVStore
	key     string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (kv *blockingMaterializationKV) Has(ctx context.Context, key []byte) (bool, error) {
	if string(key) == kv.key {
		kv.once.Do(func() { close(kv.entered) })
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-kv.release:
		}
	}
	return kv.KVStore.Has(ctx, key)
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

type iteratorErrorKV struct {
	kvstore.KVStore
	err error
}

func (kv *iteratorErrorKV) NewIterator(context.Context, []byte, []byte) kvstore.Iterator {
	return &errorIterator{err: kv.err}
}

type errorIterator struct {
	err error
}

func (it *errorIterator) Next() bool    { return false }
func (it *errorIterator) Key() []byte   { return nil }
func (it *errorIterator) Value() []byte { return nil }
func (it *errorIterator) Err() error    { return it.err }
func (it *errorIterator) Close()        {}

type valueErrorIteratorKV struct {
	kvstore.KVStore
	err error
}

func (kv *valueErrorIteratorKV) NewIterator(_ context.Context, start, _ []byte) kvstore.Iterator {
	key := append(append([]byte(nil), start...), "value-error"...)
	return &valueErrorIterator{key: key, err: kv.err}
}

type valueErrorIterator struct {
	key       []byte
	err       error
	advanced  bool
	valueRead bool
}

func (it *valueErrorIterator) Next() bool {
	if it.advanced {
		return false
	}
	it.advanced = true
	return true
}

func (it *valueErrorIterator) Key() []byte { return it.key }
func (it *valueErrorIterator) Value() []byte {
	it.valueRead = true
	return nil
}
func (it *valueErrorIterator) Err() error {
	if it.valueRead {
		return it.err
	}
	return nil
}
func (it *valueErrorIterator) Close() {}

func (kv *getErrorKV) Get(ctx context.Context, key []byte) ([]byte, error) {
	if string(key) == kv.failKey {
		return nil, kv.err
	}
	return kv.KVStore.Get(ctx, key)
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

// === Versioned ArcTable Tests ===

func TestVersionedArcTableNew(t *testing.T) {
	kv := memory.New()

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

func TestVersionedArcTableUpdate(t *testing.T) {
	kv := memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "versioned-graph"
	root1 := newTestCID([]byte("root1"))
	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))

	// Create first version (no parent)
	arcs1 := map[string]cid.Cid{
		"a": target1,
		"b": target2,
	}
	err = arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, arcs1))
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	// Get at root1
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
}

func TestVersionedArcTableVersionChain(t *testing.T) {
	kv := memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "chain-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	root3 := newTestCID([]byte("root3"))

	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))
	target3 := newTestCID([]byte("target3"))

	// Version 1: a -> target1, b -> target2
	arcs1 := map[string]cid.Cid{
		"a": target1,
		"b": target2,
	}
	err = arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, arcs1))
	if err != nil {
		t.Fatalf("Update v1 failed: %v", err)
	}

	// Version 2: a -> target3 (override), b unchanged
	arcs2 := map[string]cid.Cid{
		"a": target3,
	}
	err = arctable.Update(ctx, namespace, root2, root1, testArcSet(t, arcs2))
	if err != nil {
		t.Fatalf("Update v2 failed: %v", err)
	}

	// Version 3: c -> target3 (new), a and b unchanged
	arcs3 := map[string]cid.Cid{
		"c": target3,
	}
	err = arctable.Update(ctx, namespace, root3, root2, testArcSet(t, arcs3))
	if err != nil {
		t.Fatalf("Update v3 failed: %v", err)
	}

	// Test resolution at root3

	// a should resolve to target3 (overridden at v2)
	got, err := arctable.Get(ctx, namespace, root3, arcset.CanonicalizePath("a"))
	if err != nil {
		t.Fatalf("Get a at root3 failed: %v", err)
	}
	if !got.Equals(target3) {
		t.Error("a at root3 should be target3")
	}

	// b should resolve to target2 (from v1)
	got, err = arctable.Get(ctx, namespace, root3, arcset.CanonicalizePath("b"))
	if err != nil {
		t.Fatalf("Get b at root3 failed: %v", err)
	}
	if !got.Equals(target2) {
		t.Error("b at root3 should be target2")
	}

	// c should resolve to target3 (new at v3)
	got, err = arctable.Get(ctx, namespace, root3, arcset.CanonicalizePath("c"))
	if err != nil {
		t.Fatalf("Get c at root3 failed: %v", err)
	}
	if !got.Equals(target3) {
		t.Error("c at root3 should be target3")
	}

	// Test resolution at root2

	// a at root2 should be target3
	got, err = arctable.Get(ctx, namespace, root2, arcset.CanonicalizePath("a"))
	if err != nil {
		t.Fatalf("Get a at root2 failed: %v", err)
	}
	if !got.Equals(target3) {
		t.Error("a at root2 should be target3")
	}

	// b at root2 should be target2
	got, err = arctable.Get(ctx, namespace, root2, arcset.CanonicalizePath("b"))
	if err != nil {
		t.Fatalf("Get b at root2 failed: %v", err)
	}
	if !got.Equals(target2) {
		t.Error("b at root2 should be target2")
	}

	// c at root2 should not exist
	_, err = arctable.Get(ctx, namespace, root2, arcset.CanonicalizePath("c"))
	if err == nil {
		t.Error("c at root2 should not exist")
	}

	// Test resolution at root1

	got, err = arctable.Get(ctx, namespace, root1, arcset.CanonicalizePath("a"))
	if err != nil {
		t.Fatalf("Get a at root1 failed: %v", err)
	}
	if !got.Equals(target1) {
		t.Error("a at root1 should be target1")
	}
}

func TestVersionedArcTableSnapshotBypassesAndPreservesStorageLineage(t *testing.T) {
	store := memory.New()
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}
	namespace := "snapshot-graph"
	root1 := newTestCID([]byte("snapshot-root-1"))
	root2 := newTestCID([]byte("snapshot-root-2"))
	oldA := newTestCID([]byte("old-a"))
	newA := newTestCID([]byte("new-a"))
	b := newTestCID([]byte("b"))
	if err := table.Update(t.Context(), namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{"a": oldA, "b": b})); err != nil {
		t.Fatal(err)
	}
	if err := table.Update(t.Context(), namespace, root2, root1, testArcSet(t, map[string]cid.Cid{"a": newA})); err != nil {
		t.Fatal(err)
	}
	snapshot, err := table.Snapshot(t.Context(), namespace, root2)
	if err != nil {
		t.Fatal(err)
	}
	if err := table.CreateSnapshot(t.Context(), namespace, root2, snapshot); err != nil {
		t.Fatal(err)
	}
	if parent, err := table.GetParent(t.Context(), namespace, root2); err != nil || !parent.Equals(root1) {
		t.Fatalf("snapshot parent metadata error = %v", err)
	}
	if err := store.Delete(t.Context(), keyspace.VersionBlockKey(namespace, root1)); err != nil {
		t.Fatal(err)
	}
	got, err := table.Get(t.Context(), namespace, root2, arcset.CanonicalizePath("b"))
	if err != nil || !got.Equals(b) {
		t.Fatalf("snapshoted inherited value = %s, err=%v", got, err)
	}
}

func TestVersionedArcTableReusesMaterializedRootAcrossABA(t *testing.T) {
	store := memory.New()
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}
	namespace := "aba-graph"
	rootA := newTestCID([]byte("aba-root-a"))
	rootB := newTestCID([]byte("aba-root-b"))
	oldA := newTestCID([]byte("aba-old-a"))
	newA := newTestCID([]byte("aba-new-a"))
	stable := newTestCID([]byte("aba-stable"))

	if err := table.Update(t.Context(), namespace, rootA, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": oldA,
		"b": stable,
	})); err != nil {
		t.Fatal(err)
	}
	if err := table.Update(t.Context(), namespace, rootB, rootA, testArcSet(t, map[string]cid.Cid{"a": newA})); err != nil {
		t.Fatal(err)
	}

	// Returning from B to the already content-addressed A is a checkout. It
	// must not rewrite A's storage parent to B and create A -> B -> A.
	if err := table.Update(t.Context(), namespace, rootA, rootB, testArcSet(t, map[string]cid.Cid{"a": oldA})); err != nil {
		t.Fatal(err)
	}
	parent, err := table.GetParent(t.Context(), namespace, rootA)
	if err != nil {
		t.Fatal(err)
	}
	if parent.Defined() {
		t.Fatalf("reused root A parent = %s, want undefined", parent)
	}
	got, err := table.Snapshot(t.Context(), namespace, rootA)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := arcset.ToPathMap(got)
	if err != nil {
		t.Fatal(err)
	}
	if !paths[arcset.CanonicalizePath("a")].Equals(oldA) || !paths[arcset.CanonicalizePath("b")].Equals(stable) {
		t.Fatalf("reused root A snapshot = %#v", paths)
	}
	if _, err := table.Snapshot(t.Context(), namespace, rootB); err != nil {
		t.Fatalf("root B traverses a cycle after A checkout: %v", err)
	}
}

func TestVersionedArcTableSnapshotCannotBePollutedByRepeatedUpdate(t *testing.T) {
	store := memory.New()
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}
	namespace := "snapshot-update-race"
	root1 := newTestCID([]byte("snapshot-race-root-1"))
	root2 := newTestCID([]byte("snapshot-race-root-2"))
	target1 := newTestCID([]byte("snapshot-race-target-1"))
	target2 := newTestCID([]byte("snapshot-race-target-2"))
	if err := table.Update(t.Context(), namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{"a": target1})); err != nil {
		t.Fatal(err)
	}
	delta := testArcSet(t, map[string]cid.Cid{"a": target2})
	if err := table.Update(t.Context(), namespace, root2, root1, delta); err != nil {
		t.Fatal(err)
	}
	snapshot, err := table.Snapshot(t.Context(), namespace, root2)
	if err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		errs <- table.CreateSnapshot(t.Context(), namespace, root2, snapshot)
	}()
	go func() {
		<-start
		errs <- table.Update(t.Context(), namespace, root2, root1, delta)
	}()
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}

	if parent, err := table.GetParent(t.Context(), namespace, root2); err != nil || !parent.Equals(root1) {
		t.Fatalf("snapshot root parent = %s, err=%v", parent, err)
	}
	state, err := store.Get(t.Context(), keyspace.VersionBlockKey(namespace, root2))
	block, decodeErr := lineage.Decode(state)
	if err != nil || decodeErr != nil || !block.Parent.Equals(root1) {
		t.Fatalf("snapshot materialization state = %v, err=%v", state, err)
	}
	got, err := table.Get(t.Context(), namespace, root2, arcset.CanonicalizePath("a"))
	if err != nil || !got.Equals(target2) {
		t.Fatalf("snapshoted value = %s, err=%v", got, err)
	}
	reopened, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.Update(t.Context(), namespace, root2, root1, delta); err != nil {
		t.Fatal(err)
	}
	if parent, err := reopened.GetParent(t.Context(), namespace, root2); err != nil || !parent.Equals(root1) {
		t.Fatalf("reopened snapshot root parent = %s, err=%v", parent, err)
	}
}

func TestVersionedArcTableGetParent(t *testing.T) {
	kv := memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "parent-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))

	arcs1 := map[string]cid.Cid{
		"a": newTestCID([]byte("target1")),
	}
	arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, arcs1))

	arcs2 := map[string]cid.Cid{
		"b": newTestCID([]byte("target2")),
	}
	arctable.Update(ctx, namespace, root2, root1, testArcSet(t, arcs2))

	// GetParent
	parent, err := arctable.GetParent(ctx, namespace, root2)
	if err != nil {
		t.Fatalf("GetParent failed: %v", err)
	}
	if !parent.Equals(root1) {
		t.Error("parent of root2 should be root1")
	}

	// First version has no parent
	parent, err = arctable.GetParent(ctx, namespace, root1)
	if err != nil {
		t.Fatalf("GetParent root1 failed: %v", err)
	}
	if parent != cid.Undef {
		t.Error("root1 should have no parent")
	}
}

func TestVersionedArcTablePreviousIsAUserArc(t *testing.T) {
	store := memory.New()
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}

	namespace := "previous-user-arc"
	root1 := newTestCID([]byte("previous-root-1"))
	root2 := newTestCID([]byte("previous-root-2"))
	root3 := newTestCID([]byte("previous-root-3"))
	target1 := newTestCID([]byte("previous-target-1"))
	target2 := newTestCID([]byte("previous-target-2"))
	path := arcset.CanonicalizePath("@previous")

	if err := table.Update(t.Context(), namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"@previous": target1,
	})); err != nil {
		t.Fatal(err)
	}
	if err := table.Update(t.Context(), namespace, root2, root1, testArcSet(t, map[string]cid.Cid{
		"other": newTestCID([]byte("other-target")),
	})); err != nil {
		t.Fatal(err)
	}

	got, err := table.Get(t.Context(), namespace, root2, path)
	if err != nil || !got.Equals(target1) {
		t.Fatalf("inherited @previous = %s, %v; want %s", got, err, target1)
	}
	parent, err := table.GetParent(t.Context(), namespace, root2)
	if err != nil || !parent.Equals(root1) {
		t.Fatalf("root2 parent = %s, %v; want %s", parent, err, root1)
	}
	snapshot, err := table.Snapshot(t.Context(), namespace, root2)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := snapshot.Get(path); !ok || !got.Equals(target1) {
		t.Fatalf("snapshot @previous = %s, %v; want %s", got, ok, target1)
	}
	iter := table.Iterate(t.Context(), namespace, root2)
	defer iter.Close()
	found := false
	for {
		iterPath, iterTarget, ok := iter.Next()
		if !ok {
			break
		}
		if iterPath == path {
			found = iterTarget.Equals(target1)
		}
	}
	if err := iter.Err(); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("iterator did not expose the user @previous arc")
	}

	if err := table.Update(t.Context(), namespace, root3, root2, testArcSet(t, map[string]cid.Cid{
		"@previous": target2,
	})); err != nil {
		t.Fatal(err)
	}
	got, err = table.Get(t.Context(), namespace, root3, path)
	if err != nil || !got.Equals(target2) {
		t.Fatalf("overwritten @previous = %s, %v; want %s", got, err, target2)
	}
	parent, err = table.GetParent(t.Context(), namespace, root3)
	if err != nil || !parent.Equals(root2) {
		t.Fatalf("root3 parent = %s, %v; want %s", parent, err, root2)
	}
}

func TestVersionedArcTableSnapshot(t *testing.T) {
	kv := memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "snapshot-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))

	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))

	arcs1 := map[string]cid.Cid{
		"a": target1,
	}
	arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, arcs1))

	arcs2 := map[string]cid.Cid{
		"b": target2,
	}
	arctable.Update(ctx, namespace, root2, root1, testArcSet(t, arcs2))

	// Snapshot at root2
	snapshot, err := arctable.Snapshot(ctx, namespace, root2)
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	got, ok := snapshot.Get(arcset.CanonicalizePath("a"))
	if !ok {
		t.Error("expected to find 'a' at root2 snapshot")
	}
	if !got.Equals(target1) {
		t.Error("wrong value for 'a'")
	}

	got, ok = snapshot.Get(arcset.CanonicalizePath("b"))
	if !ok {
		t.Error("expected to find 'b' at root2 snapshot")
	}
	if !got.Equals(target2) {
		t.Error("wrong value for 'b'")
	}

	// Len
	if snapshot.Len() != 2 {
		t.Errorf("expected Len 2, got %d", snapshot.Len())
	}
}

func TestSnapshotWithWorkBudgetBoundsPhysicalVersionLineage(t *testing.T) {
	store, err := kvbadger.New(kvbadger.WithInMemory(true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}

	const namespace = "budgeted-snapshot"
	target := newTestCID([]byte("budgeted-target"))
	parent := cid.Undef
	var head cid.Cid
	for index := 0; index < 4; index++ {
		head = newTestCID([]byte(fmt.Sprintf("budgeted-root-%d", index)))
		if err := table.Update(
			t.Context(),
			namespace,
			head,
			parent,
			testArcSet(t, map[string]cid.Cid{"same": target}),
		); err != nil {
			t.Fatal(err)
		}
		parent = head
	}

	snapshot, err := table.Snapshot(t.Context(), namespace, head)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Len() != 1 {
		t.Fatalf("flattened snapshot length = %d, want 1", snapshot.Len())
	}
	if _, err := table.SnapshotWithWorkBudget(t.Context(), namespace, head, nil); err == nil {
		t.Fatal("budgeted snapshot accepted a nil work budget")
	}

	budget := &snapshotWorkBudget{remaining: 5}
	snapshot, err = table.SnapshotWithWorkBudget(t.Context(), namespace, head, budget)
	if !errors.Is(err, errSnapshotWorkExhausted) {
		t.Fatalf("budgeted snapshot error = %v", err)
	}
	if snapshot != nil {
		t.Fatalf("budgeted snapshot = %#v, want nil", snapshot)
	}
	if budget.spent != 5 {
		t.Fatalf("physical read work = %d, want 5", budget.spent)
	}
}

func TestVersionedArcTableBatchGet(t *testing.T) {
	kv := memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "batchget-graph"
	root1 := newTestCID([]byte("root1"))
	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))
	target3 := newTestCID([]byte("target3"))

	// Setup arcs at root1
	arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target1,
		"b": target2,
		"c": target3,
	}))

	// Test: all paths found
	results, err := arctable.BatchGet(ctx, namespace, root1, testPathSlice([]string{"a", "b", "c"}))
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
	results, err = arctable.BatchGet(ctx, namespace, root1, testPathSlice([]string{"a", "notexist", "b"}))
	if err != nil {
		t.Fatalf("BatchGet with missing paths failed: %v", err)
	}
	if len(results) != 2 {
		t.Errorf("expected 2 results (missing path omitted), got %d", len(results))
	}

	// Test: empty paths
	results, err = arctable.BatchGet(ctx, namespace, root1, testPathSlice([]string{}))
	if err != nil {
		t.Fatalf("BatchGet with empty paths failed: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results for empty paths, got %d", len(results))
	}

	// Test: all paths not found
	results, err = arctable.BatchGet(ctx, namespace, root1, testPathSlice([]string{"x", "y", "z"}))
	if err != nil {
		t.Fatalf("BatchGet with all missing paths failed: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results, got %d", len(results))
	}
}

func TestVersionedArcTableBatchGetVersionChain(t *testing.T) {
	kv := memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "batchget-chain-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	root3 := newTestCID([]byte("root3"))

	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))
	target3 := newTestCID([]byte("target3"))
	target4 := newTestCID([]byte("target4"))

	// v1: a, b
	arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target1,
		"b": target2,
	}))

	// v2: c (new), a overridden
	arctable.Update(ctx, namespace, root2, root1, testArcSet(t, map[string]cid.Cid{
		"a": target3,
		"c": target3,
	}))

	// v3: d (new)
	arctable.Update(ctx, namespace, root3, root2, testArcSet(t, map[string]cid.Cid{
		"d": target4,
	}))

	// BatchGet at root3 should find all paths
	results, err := arctable.BatchGet(ctx, namespace, root3, testPathSlice([]string{"a", "b", "c", "d"}))
	if err != nil {
		t.Fatalf("BatchGet root3 failed: %v", err)
	}
	if len(results) != 4 {
		t.Errorf("expected 4 results, got %d", len(results))
	}

	// a should be target3 (overridden at v2)
	if !results["a"].Equals(target3) {
		t.Error("'a' should be target3 (overridden)")
	}

	// b should be target2 (from v1)
	if !results["b"].Equals(target2) {
		t.Error("'b' should be target2 (from v1)")
	}

	// c should be target3 (from v2)
	if !results["c"].Equals(target3) {
		t.Error("'c' should be target3 (from v2)")
	}

	// d should be target4 (from v3)
	if !results["d"].Equals(target4) {
		t.Error("'d' should be target4 (from v3)")
	}

	// BatchGet at root2 should not find 'd'
	results, err = arctable.BatchGet(ctx, namespace, root2, testPathSlice([]string{"a", "b", "c", "d"}))
	if err != nil {
		t.Fatalf("BatchGet root2 failed: %v", err)
	}
	if len(results) != 3 {
		t.Errorf("expected 3 results at root2, got %d", len(results))
	}
	if results["d"] != cid.Undef {
		t.Error("'d' should not be found at root2")
	}

	// BatchGet at root1 should find original 'a'
	results, err = arctable.BatchGet(ctx, namespace, root1, testPathSlice([]string{"a", "b", "c"}))
	if err != nil {
		t.Fatalf("BatchGet root1 failed: %v", err)
	}
	if len(results) != 2 {
		t.Errorf("expected 2 results at root1, got %d", len(results))
	}
	if !results["a"].Equals(target1) {
		t.Error("'a' at root1 should be target1 (original)")
	}
	if !results["b"].Equals(target2) {
		t.Error("'b' at root1 should be target2")
	}
	if results["c"] != cid.Undef {
		t.Error("'c' should not be found at root1")
	}
}

func TestVersionedArcTableBatchGetWithTombstone(t *testing.T) {
	kv := memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "batchget-tombstone-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	root3 := newTestCID([]byte("root3"))

	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))
	target3 := newTestCID([]byte("target3"))

	// v1: a, b, c
	arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target1,
		"b": target2,
		"c": target3,
	}))

	// v2: delete 'a' (tombstone), add 'd'
	arctable.Update(ctx, namespace, root2, root1, testArcSet(t, map[string]cid.Cid{
		"a": cid.Undef, // tombstone
		"d": target3,
	}))

	// v3: delete 'b' (tombstone)
	arctable.Update(ctx, namespace, root3, root2, testArcSet(t, map[string]cid.Cid{
		"b": cid.Undef, // tombstone
	}))

	// BatchGet at root3: a and b deleted, c and d exist
	results, err := arctable.BatchGet(ctx, namespace, root3, testPathSlice([]string{"a", "b", "c", "d"}))
	if err != nil {
		t.Fatalf("BatchGet root3 failed: %v", err)
	}
	if len(results) != 2 {
		t.Errorf("expected 2 results (a,b deleted), got %d", len(results))
	}
	if results["a"] != cid.Undef {
		t.Error("'a' should be deleted (tombstone)")
	}
	if results["b"] != cid.Undef {
		t.Error("'b' should be deleted (tombstone)")
	}
	if !results["c"].Equals(target3) {
		t.Error("'c' should still exist")
	}
	if !results["d"].Equals(target3) {
		t.Error("'d' should exist")
	}

	// BatchGet at root2: only 'a' deleted
	results, err = arctable.BatchGet(ctx, namespace, root2, testPathSlice([]string{"a", "b", "c", "d"}))
	if err != nil {
		t.Fatalf("BatchGet root2 failed: %v", err)
	}
	if len(results) != 3 {
		t.Errorf("expected 3 results at root2, got %d", len(results))
	}
	if results["a"] != cid.Undef {
		t.Error("'a' should be deleted at root2")
	}
	if !results["b"].Equals(target2) {
		t.Error("'b' should still exist at root2")
	}

	// BatchGet at root1: all exist
	results, err = arctable.BatchGet(ctx, namespace, root1, testPathSlice([]string{"a", "b", "c"}))
	if err != nil {
		t.Fatalf("BatchGet root1 failed: %v", err)
	}
	if len(results) != 3 {
		t.Errorf("expected 3 results at root1, got %d", len(results))
	}
	if !results["a"].Equals(target1) {
		t.Error("'a' should exist at root1")
	}
}

func TestVersionedArcTableBatchGetMultipleNamespaces(t *testing.T) {
	kv := memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	root1a := newTestCID([]byte("root1a"))
	root1b := newTestCID([]byte("root1b"))
	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))

	// Different namespaces
	arctable.Update(ctx, "namespace1", root1a, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target1,
		"b": target1,
	}))
	arctable.Update(ctx, "namespace2", root1b, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target2,
		"b": target2,
	}))

	// BatchGet in different namespaces should be independent
	results1, _ := arctable.BatchGet(ctx, "namespace1", root1a, testPathSlice([]string{"a", "b"}))
	results2, _ := arctable.BatchGet(ctx, "namespace2", root1b, testPathSlice([]string{"a", "b"}))

	if len(results1) != 2 || len(results2) != 2 {
		t.Error("expected 2 results in each namespace")
	}

	if !results1["a"].Equals(target1) {
		t.Error("namespace1 should have target1")
	}
	if !results2["a"].Equals(target2) {
		t.Error("namespace2 should have target2")
	}
}

func TestVersionedArcTableBatchGetParentReadError(t *testing.T) {
	kv := memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "batchget-parent-error-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))

	if err := arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target1,
	})); err != nil {
		t.Fatalf("Update root1 failed: %v", err)
	}
	if err := arctable.Update(ctx, namespace, root2, root1, testArcSet(t, map[string]cid.Cid{
		"b": target2,
	})); err != nil {
		t.Fatalf("Update root2 failed: %v", err)
	}

	parentErr := errors.New("injected parent read failure")
	prevKey := keyspace.VersionBlockKey(namespace, root2)
	failingTable, err := NewArcTable(WithKVStore(&getErrorKV{
		KVStore: kv,
		failKey: string(prevKey),
		err:     parentErr,
	}))
	if err != nil {
		t.Fatalf("NewArcTable with failing kv failed: %v", err)
	}

	results, err := failingTable.BatchGet(ctx, namespace, root2, testPathSlice([]string{"a"}))
	if !errors.Is(err, parentErr) {
		t.Fatalf("BatchGet error = %v, want parent read error", err)
	}
	if results != nil {
		t.Fatalf("BatchGet results = %v, want nil on parent read error", results)
	}

	snapshot, err := failingTable.Snapshot(ctx, namespace, root2)
	if !errors.Is(err, parentErr) {
		t.Fatalf("Snapshot error = %v, want parent read error", err)
	}
	if snapshot != nil {
		t.Fatalf("Snapshot = %v, want nil on parent read error", snapshot)
	}
}

func TestVersionedArcTableBatchGetInvalidParentCID(t *testing.T) {
	kv := memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "batchget-invalid-parent-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))

	if err := arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{
		"a": target1,
	})); err != nil {
		t.Fatalf("Update root1 failed: %v", err)
	}
	if err := arctable.Update(ctx, namespace, root2, root1, testArcSet(t, map[string]cid.Cid{
		"b": target2,
	})); err != nil {
		t.Fatalf("Update root2 failed: %v", err)
	}

	prevKey := keyspace.VersionBlockKey(namespace, root2)
	if err := kv.Put(ctx, prevKey, []byte("MALTLINEAGE\x09not-a-cid\x00")); err != nil {
		t.Fatalf("corrupt parent metadata failed: %v", err)
	}

	results, err := arctable.BatchGet(ctx, namespace, root2, testPathSlice([]string{"a"}))
	if err == nil {
		t.Fatal("BatchGet succeeded, want invalid parent CID error")
	}
	if !strings.Contains(err.Error(), "invalid parent version CID") {
		t.Fatalf("BatchGet error = %v, want invalid parent version CID", err)
	}
	if results != nil {
		t.Fatalf("BatchGet results = %v, want nil on invalid parent CID", results)
	}

	snapshot, err := arctable.Snapshot(ctx, namespace, root2)
	if err == nil || !strings.Contains(err.Error(), "invalid parent version CID") {
		t.Fatalf("Snapshot error = %v, want invalid parent version CID", err)
	}
	if snapshot != nil {
		t.Fatalf("Snapshot = %v, want nil on invalid parent CID", snapshot)
	}

	iter := arctable.Iterate(ctx, namespace, root2)
	defer iter.Close()
	if _, _, ok := iter.Next(); ok {
		t.Fatal("Iterate returned data from a version with an invalid parent")
	}
	if err := iter.Err(); err == nil || !strings.Contains(err.Error(), "invalid parent version CID") {
		t.Fatalf("Iterate error = %v, want invalid parent version CID", err)
	}
	if _, _, ok := iter.Next(); ok {
		t.Fatal("Iterate resumed after an invalid parent error")
	}
}

func TestVersionedArcTableHasNoFixedVersionChainDepthLimit(t *testing.T) {
	store := memory.New()
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	namespace := "depth-limit"
	path := arcset.CanonicalizePath("oldest")
	target := newTestCID([]byte("oldest-target"))
	const formerDepthLimit = 1000
	roots := make([]cid.Cid, formerDepthLimit+1)
	parent := cid.Undef
	for i := range roots {
		roots[i] = newTestCID([]byte(fmt.Sprintf("depth-root-%d", i)))
		var arcs arcset.ArcSet = arcset.NewSet()
		if i == 0 {
			arcs = testArcSet(t, map[string]cid.Cid{path.String(): target})
		}
		if err := table.Update(ctx, namespace, roots[i], parent, arcs); err != nil {
			t.Fatalf("Update version %d: %v", i, err)
		}
		parent = roots[i]
	}

	exactRoot := roots[formerDepthLimit]
	got, err := table.Get(ctx, namespace, exactRoot, path)
	if err != nil || !got.Equals(target) {
		t.Fatalf("Get across %d versions = %s, %v", formerDepthLimit+1, got, err)
	}
	batch, err := table.BatchGet(ctx, namespace, exactRoot, []arcset.Path{path})
	if err != nil || !batch[path].Equals(target) {
		t.Fatalf("BatchGet across %d versions = %v, %v", formerDepthLimit+1, batch, err)
	}
	snapshot, err := table.Snapshot(ctx, namespace, exactRoot)
	if err != nil {
		t.Fatalf("Snapshot across %d versions: %v", formerDepthLimit+1, err)
	}
	if got, ok := snapshot.Get(path); !ok || !got.Equals(target) {
		t.Fatalf("Snapshot across %d versions omitted oldest arc", formerDepthLimit+1)
	}
	iter := table.Iterate(ctx, namespace, exactRoot)
	if gotPath, gotTarget, ok := iter.Next(); !ok || gotPath != path || !gotTarget.Equals(target) {
		t.Fatalf("Iterate across %d versions = (%q, %s, %v)", formerDepthLimit+1, gotPath, gotTarget, ok)
	}
	if _, _, ok := iter.Next(); ok || iter.Err() != nil {
		t.Fatalf("Iterate across %d versions ended with ok=%v err=%v", formerDepthLimit+1, ok, iter.Err())
	}
	iter.Close()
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

func TestVersionedArcTableRejectsParentCycles(t *testing.T) {
	store := memory.New()
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	namespace := "cycle"
	left := newTestCID([]byte("cycle-left"))
	right := newTestCID([]byte("cycle-right"))
	if err := store.Put(ctx, keyspace.VersionBlockKey(namespace, left), mustBlock(t, right, nil)); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, keyspace.VersionBlockKey(namespace, right), mustBlock(t, left, nil)); err != nil {
		t.Fatal(err)
	}
	path := arcset.CanonicalizePath("missing")
	if _, err := table.Get(ctx, namespace, left, path); !errors.Is(err, ErrVersionChainCycle) {
		t.Fatalf("Get cycle error = %v", err)
	}
	if result, err := table.BatchGet(ctx, namespace, left, []arcset.Path{path}); !errors.Is(err, ErrVersionChainCycle) || result != nil {
		t.Fatalf("BatchGet cycle = %v, %v", result, err)
	}
	if snapshot, err := table.Snapshot(ctx, namespace, left); !errors.Is(err, ErrVersionChainCycle) || snapshot != nil {
		t.Fatalf("Snapshot cycle = %v, %v", snapshot, err)
	}
	iterator := table.Iterate(ctx, namespace, left)
	if _, _, ok := iterator.Next(); ok || !errors.Is(iterator.Err(), ErrVersionChainCycle) {
		t.Fatalf("Iterate cycle ok=%v err=%v", ok, iterator.Err())
	}
	iterator.Close()
}

func TestVersionedArcTableRejectsUnmaterializedAncestorCycle(t *testing.T) {
	store := memory.New()
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}
	namespace := "unmaterialized-ancestor"
	rootA := newTestCID([]byte("ancestor-a"))
	rootB := newTestCID([]byte("ancestor-b"))
	if err := table.Update(t.Context(), namespace, rootB, rootA, arcset.NewSet()); err != nil {
		t.Fatal(err)
	}
	if err := table.Update(t.Context(), namespace, rootA, rootB, arcset.NewSet()); !errors.Is(err, ErrVersionChainCycle) {
		t.Fatalf("ancestor cycle error = %v", err)
	}
	if present, err := table.HasMaterializedRoot(t.Context(), namespace, rootA); err != nil || present {
		t.Fatalf("rejected root materialized = %v, %v", present, err)
	}
	if _, err := store.Get(t.Context(), keyspace.VersionBlockKey(namespace, rootA)); !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatalf("rejected root marker error = %v", err)
	}
	// Removing the block removes the durable materialization evidence.
	if err := store.Delete(t.Context(), keyspace.VersionBlockKey(namespace, rootB)); err != nil {
		t.Fatal(err)
	}
	if present, err := table.HasMaterializedRoot(t.Context(), namespace, rootB); err != nil || present {
		t.Fatalf("unmarked root materialized = %v, %v", present, err)
	}
}

func TestVersionedArcTableConcurrentMutualParentsCannotCreateCycle(t *testing.T) {
	store := memory.New()
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}
	namespace := "concurrent-mutual-parents"
	left := newTestCID([]byte("concurrent-left"))
	right := newTestCID([]byte("concurrent-right"))
	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		errs <- table.Update(t.Context(), namespace, left, right, arcset.NewSet())
	}()
	go func() {
		<-start
		errs <- table.Update(t.Context(), namespace, right, left, arcset.NewSet())
	}()
	close(start)
	rejected := 0
	for range 2 {
		if err := <-errs; errors.Is(err, ErrVersionChainCycle) {
			rejected++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if rejected != 1 {
		t.Fatalf("rejected mutual-parent updates = %d, want 1", rejected)
	}
	leftParent, err := table.GetParent(t.Context(), namespace, left)
	if err != nil {
		t.Fatal(err)
	}
	rightParent, err := table.GetParent(t.Context(), namespace, right)
	if err != nil {
		t.Fatal(err)
	}
	if leftParent.Defined() == rightParent.Defined() {
		t.Fatalf("mutual parent result left=%s right=%s; want exactly one physical parent", leftParent, rightParent)
	}
	if _, err := table.Snapshot(t.Context(), namespace, left); err != nil {
		t.Fatalf("left snapshot: %v", err)
	}
	if _, err := table.Snapshot(t.Context(), namespace, right); err != nil {
		t.Fatalf("right snapshot: %v", err)
	}
}

func TestVersionedArcTableCrossInstanceWaiterHonorsContext(t *testing.T) {
	store := memory.New()
	namespace := "cross-instance-lock"
	root := newTestCID([]byte("cross-instance-root"))
	blocking := &blockingMaterializationKV{
		KVStore: store,
		key:     string(keyspace.VersionBlockKey(namespace, root)),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	first, err := NewArcTable(WithKVStore(blocking))
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewArcTable(WithKVStore(blocking))
	if err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- first.Update(t.Context(), namespace, root, cid.Undef, arcset.NewSet())
	}()
	<-blocking.entered
	waitCtx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := second.Update(waitCtx, namespace, root, cid.Undef, arcset.NewSet()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled cross-instance waiter error = %v", err)
	}
	close(blocking.release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if size := materializationLocks.size(); size != 0 {
		t.Fatalf("materialization lock entries after release = %d", size)
	}
}

func TestVersionedArcTableIteratorBackendErrorIsSticky(t *testing.T) {
	backendErr := errors.New("injected iterator failure")
	ctx, cancel := context.WithCancel(t.Context())
	root := newTestCID([]byte("iterator-error-root"))
	table, err := NewArcTable(WithKVStore(&iteratorErrorKV{
		KVStore: completeTestStore(t, root),
		err:     backendErr,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if snapshot, err := table.Snapshot(ctx, "namespace", root); !errors.Is(err, backendErr) || snapshot != nil {
		t.Fatalf("Snapshot iterator failure = %v, %v; want nil and backend error", snapshot, err)
	}
	iter := table.Iterate(ctx, "namespace", root)
	if _, _, ok := iter.Next(); ok || !errors.Is(iter.Err(), backendErr) {
		t.Fatalf("Iterate backend failure: ok=%v err=%v", ok, iter.Err())
	}
	cancel()
	if _, _, ok := iter.Next(); ok || !errors.Is(iter.Err(), backendErr) {
		t.Fatalf("Iterate error was not sticky after cancellation: ok=%v err=%v", ok, iter.Err())
	}
	iter.Close()
}

func TestVersionedArcTableIteratorValueErrorIsSticky(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "backend", err: errors.New("injected value failure")},
		{name: "context", err: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := newTestCID([]byte("value-error-root"))
			table, err := NewArcTable(WithKVStore(&valueErrorIteratorKV{
				KVStore: completeTestStore(t, root),
				err:     test.err,
			}))
			if err != nil {
				t.Fatal(err)
			}

			iter := table.Iterate(t.Context(), "namespace", root)
			defer iter.Close()
			if _, _, ok := iter.Next(); ok || !errors.Is(iter.Err(), test.err) {
				t.Fatalf("Iterate value failure: ok=%v err=%v", ok, iter.Err())
			}
			if strings.Contains(iter.Err().Error(), "invalid parent version CID") {
				t.Fatalf("Iterate masked value failure as CID failure: %v", iter.Err())
			}
			if _, _, ok := iter.Next(); ok || !errors.Is(iter.Err(), test.err) {
				t.Fatalf("Iterate value error was not sticky: ok=%v err=%v", ok, iter.Err())
			}
		})
	}
}

func TestVersionedArcTableDeleteViaUpdate(t *testing.T) {
	kv := memory.New()
	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	namespace := "delete-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	root3 := newTestCID([]byte("root3"))

	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))

	// v1: a, b
	arcs1 := map[string]cid.Cid{
		"a": target1,
		"b": target2,
	}
	arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, arcs1))

	// v2: delete 'a' using cid.Undef (tombstone)
	arcs2 := map[string]cid.Cid{
		"a": cid.Undef, // tombstone - marks 'a' as deleted
	}
	arctable.Update(ctx, namespace, root2, root1, testArcSet(t, arcs2))

	// At root2, 'a' should not be found (tombstone stops the search)
	_, err = arctable.Get(ctx, namespace, root2, arcset.CanonicalizePath("a"))
	if err == nil {
		t.Error("'a' should be deleted at root2")
	}

	// 'b' should still be accessible (from root1)
	got, err := arctable.Get(ctx, namespace, root2, arcset.CanonicalizePath("b"))
	if err != nil {
		t.Fatalf("Get b at root2 failed: %v", err)
	}
	if !got.Equals(target2) {
		t.Error("b at root2 should be target2")
	}

	// At root1, 'a' should still exist (tombstone is at root2, not root1)
	got, err = arctable.Get(ctx, namespace, root1, arcset.CanonicalizePath("a"))
	if err != nil {
		t.Fatalf("Get a at root1 failed: %v", err)
	}
	if !got.Equals(target1) {
		t.Error("a at root1 should be target1")
	}

	// v3: add 'c', tombstone for 'a' should still be effective
	arcs3 := map[string]cid.Cid{
		"c": target1,
	}
	arctable.Update(ctx, namespace, root3, root2, testArcSet(t, arcs3))

	// At root3, 'a' should still not be found
	_, err = arctable.Get(ctx, namespace, root3, arcset.CanonicalizePath("a"))
	if err == nil {
		t.Error("'a' should be deleted at root3")
	}

	// 'b' and 'c' should work
	got, err = arctable.Get(ctx, namespace, root3, arcset.CanonicalizePath("b"))
	if err != nil {
		t.Fatalf("Get b at root3 failed: %v", err)
	}
	if !got.Equals(target2) {
		t.Error("b at root3 should be target2")
	}

	got, err = arctable.Get(ctx, namespace, root3, arcset.CanonicalizePath("c"))
	if err != nil {
		t.Fatalf("Get c at root3 failed: %v", err)
	}
	if !got.Equals(target1) {
		t.Error("c at root3 should be target1")
	}
}

func TestVersionedArcTableMultipleNamespaces(t *testing.T) {
	kv := memory.New() // Shared KVStore

	arctable, err := NewArcTable(WithKVStore(kv))
	if err != nil {
		t.Fatalf("NewArcTable failed: %v", err)
	}

	ctx := context.Background()
	root1a := newTestCID([]byte("root1a"))
	root2a := newTestCID([]byte("root2a"))

	target1 := newTestCID([]byte("target1"))
	target2 := newTestCID([]byte("target2"))

	// Create versions in different namespaces
	arctable.Update(ctx, "namespace1", root1a, cid.Undef, testArcSet(t, map[string]cid.Cid{"a": target1}))
	arctable.Update(ctx, "namespace2", root2a, cid.Undef, testArcSet(t, map[string]cid.Cid{"a": target2}))

	// Should be independent
	got1, _ := arctable.Get(ctx, "namespace1", root1a, arcset.CanonicalizePath("a"))
	got2, _ := arctable.Get(ctx, "namespace2", root2a, arcset.CanonicalizePath("a"))

	if got1.Equals(got2) {
		t.Error("different namespaces should have independent values")
	}

	if !got1.Equals(target1) {
		t.Error("namespace1 should have target1")
	}

	if !got2.Equals(target2) {
		t.Error("namespace2 should have target2")
	}

	snapshot1, err := arctable.Snapshot(ctx, "namespace1", root1a)
	if err != nil {
		t.Fatalf("Snapshot namespace1: %v", err)
	}
	if snapshot1.Len() != 1 {
		t.Fatalf("Snapshot namespace1 contained %d arcs, want 1", snapshot1.Len())
	}
	if got, ok := snapshot1.Get("a"); !ok || !got.Equals(target1) {
		t.Fatalf("Snapshot namespace1 did not preserve its root value")
	}

	crossRoot, err := arctable.Snapshot(ctx, "namespace1", root2a)
	if err != nil {
		t.Fatalf("Snapshot namespace1 with namespace2 root: %v", err)
	}
	if crossRoot.Len() != 0 {
		t.Fatalf("cross-namespace root snapshot contained %d arcs, want 0", crossRoot.Len())
	}

	iter := arctable.Iterate(ctx, "namespace1", root1a)
	defer iter.Close()
	path, target, ok := iter.Next()
	if !ok || path != "a" || !target.Equals(target1) {
		t.Fatalf("namespace1 iterator = (%q, %s, %v), want a, target1, true", path, target, ok)
	}
	if _, _, ok := iter.Next(); ok {
		t.Fatal("namespace1 iterator leaked an arc from another namespace or root")
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("namespace1 iterator error: %v", err)
	}
}

// === Bloom Filter Tests ===

func TestVersionedArcTableWithBloomCache(t *testing.T) {
	kv := memory.New()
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
}

func TestVersionedArcTableBloomPersistenceFailurePreventsCommit(t *testing.T) {
	store := memory.New()
	backendErr := errors.New("injected Bloom persistence failure")
	failingStore := &selectivePutErrorKV{KVStore: store, err: backendErr}
	cache := bloom.NewBloomCache(failingStore, 10)
	table, err := NewArcTable(WithKVStore(failingStore), WithBloomCache(cache))
	if err != nil {
		t.Fatal(err)
	}
	namespace := "versioned-bloom-failure"
	if err := table.CreateNamespace(t.Context(), namespace, nil); err != nil {
		t.Fatal(err)
	}
	failingStore.failKey = string(keyspace.BloomFilterKey(namespace))

	root := newTestCID([]byte("versioned-bloom-failure-root"))
	parent := newTestCID([]byte("versioned-bloom-failure-parent"))
	path := arcset.CanonicalizePath("path")
	err = table.Update(t.Context(), namespace, root, parent, testArcSet(t, map[string]cid.Cid{
		path.String(): newTestCID([]byte("versioned-bloom-failure-target")),
	}))
	if !errors.Is(err, backendErr) {
		t.Fatalf("Update error = %v, want Bloom persistence failure", err)
	}
	for _, key := range [][]byte{
		keyspace.VersionBlockKey(namespace, root),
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

func TestVersionedArcTableMightContainBatch(t *testing.T) {
	kv := memory.New()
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

func TestVersionedArcTableBloomFilterOptimization(t *testing.T) {
	// Test that bloom filter actually skips kvstore lookup for non-existent paths
	kv := memory.New()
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
	// should return ErrNotFound without version chain walk
	_, err = arctable.Get(ctx, namespace, root, arcset.CanonicalizePath("definitely-not-exist"))
	if err == nil {
		t.Error("expected error for non-existent path")
	}
}

func TestVersionedArcTableBloomUpdateOnUpdate(t *testing.T) {
	// Test that bloom filter is updated when arcs are added
	kv := memory.New()
	bc := bloom.NewBloomCache(kv, 100)
	arctable, _ := NewArcTable(WithKVStore(kv), WithBloomCache(bc))

	ctx := context.Background()
	namespace := "update-bloom-graph"
	root1 := newTestCID([]byte("root1"))
	root2 := newTestCID([]byte("root2"))
	target := newTestCID([]byte("target"))

	// Create namespace
	arctable.CreateNamespace(ctx, namespace, nil)

	// First update
	arctable.Update(ctx, namespace, root1, cid.Undef, testArcSet(t, map[string]cid.Cid{"a": target}))

	// Second update (adds new paths)
	arctable.Update(ctx, namespace, root2, root1, testArcSet(t, map[string]cid.Cid{"b": target}))

	// Both paths should be in bloom
	if !arctable.MightContain(ctx, namespace, arcset.CanonicalizePath("a")) {
		t.Error("'a' should be in bloom")
	}
	if !arctable.MightContain(ctx, namespace, arcset.CanonicalizePath("b")) {
		t.Error("'b' should be in bloom")
	}
}

func TestVersionedArcTableWithoutBloomCache(t *testing.T) {
	kv := memory.New()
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

// setupVersionChain creates a chain of versions and returns the latest root
func setupVersionChain(t testing.TB, ctx context.Context, arctable *ArcTable, namespace string, chainLength int) cid.Cid {
	var prevRoot cid.Cid
	var latestRoot cid.Cid

	for i := 0; i < chainLength; i++ {
		root := newTestCID([]byte(fmt.Sprintf("root%d", i)))
		arcs := map[string]cid.Cid{
			fmt.Sprintf("v%d_arc", i): newTestCID([]byte(fmt.Sprintf("target%d", i))),
		}
		arctable.Update(ctx, namespace, root, prevRoot, testArcSet(t, arcs))
		prevRoot = root
		latestRoot = root
	}
	return latestRoot
}

func BenchmarkVersionedArcTableGet(b *testing.B) {
	kv := memory.New()
	arctable, _ := NewArcTable(WithKVStore(kv))
	ctx := context.Background()
	namespace := "bench-graph"

	// Test different version chain lengths
	chainLengths := []int{1, 10, 50, 100}
	for _, length := range chainLengths {
		b.Run(fmt.Sprintf("chain_%d", length), func(b *testing.B) {
			latestRoot := setupVersionChain(b, ctx, arctable, namespace, length)

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				// Query an arc that exists at the first version (requires full chain walk)
				arctable.Get(ctx, namespace, latestRoot, arcset.CanonicalizePath("v0_arc"))
			}
		})
	}
}

func BenchmarkVersionedArcTableGetLatestVersion(b *testing.B) {
	kv := memory.New()
	arctable, _ := NewArcTable(WithKVStore(kv))
	ctx := context.Background()
	namespace := "bench-graph"

	// Test Get performance for arc at latest version (no chain walk needed)
	chainLengths := []int{1, 10, 50, 100}
	for _, length := range chainLengths {
		b.Run(fmt.Sprintf("chain_%d", length), func(b *testing.B) {
			latestRoot := setupVersionChain(b, ctx, arctable, namespace, length)

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				// Query an arc at the latest version (direct lookup)
				arctable.Get(ctx, namespace, latestRoot, arcset.CanonicalizePath(fmt.Sprintf("v%d_arc", length-1)))
			}
		})
	}
}

func BenchmarkVersionedArcTableUpdate(b *testing.B) {
	kv := memory.New()
	arctable, _ := NewArcTable(WithKVStore(kv))
	ctx := context.Background()
	namespace := "bench-graph"

	batchSizes := []int{1, 10, 100}
	for _, size := range batchSizes {
		b.Run(fmt.Sprintf("batch_%d", size), func(b *testing.B) {
			// Initial setup
			initialRoot := newTestCID([]byte("initial"))
			initialArcs := map[string]cid.Cid{
				"a": newTestCID([]byte("init")),
			}
			arctable.Update(ctx, namespace, initialRoot, cid.Undef, testArcSet(b, initialArcs))

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				newRoot := newTestCID([]byte(fmt.Sprintf("root%d", i)))
				arcs := make(map[string]cid.Cid)
				for j := 0; j < size; j++ {
					arcs[fmt.Sprintf("arc%d", j)] = newTestCID([]byte(fmt.Sprintf("val%d_%d", i, j)))
				}
				arctable.Update(ctx, namespace, newRoot, initialRoot, testArcSet(b, arcs))
			}
		})
	}
}

func BenchmarkVersionedArcTableSnapshot(b *testing.B) {
	kv := memory.New()
	arctable, _ := NewArcTable(WithKVStore(kv))
	ctx := context.Background()
	namespace := "bench-graph"

	chainLengths := []int{1, 10, 20}
	for _, length := range chainLengths {
		b.Run(fmt.Sprintf("chain_%d", length), func(b *testing.B) {
			latestRoot := setupVersionChain(b, ctx, arctable, namespace, length)

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				snapshot, _ := arctable.Snapshot(ctx, namespace, latestRoot)
				snapshot.Get(arcset.CanonicalizePath("v0_arc"))
			}
		})
	}
}

func BenchmarkVersionedArcTableIterate(b *testing.B) {
	kv := memory.New()
	arctable, _ := NewArcTable(WithKVStore(kv))
	ctx := context.Background()
	namespace := "bench-graph"

	chainLengths := []int{1, 10, 20}
	for _, length := range chainLengths {
		b.Run(fmt.Sprintf("chain_%d", length), func(b *testing.B) {
			latestRoot := setupVersionChain(b, ctx, arctable, namespace, length)

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				iter := arctable.Iterate(ctx, namespace, latestRoot)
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

func BenchmarkVersionedArcTableGetParent(b *testing.B) {
	kv := memory.New()
	arctable, _ := NewArcTable(WithKVStore(kv))
	namespace := "bench-graph"

	chainLengths := []int{10, 50, 100}
	for _, length := range chainLengths {
		b.Run(fmt.Sprintf("chain_%d", length), func(b *testing.B) {
			ctx := context.Background()
			latestRoot := setupVersionChain(b, ctx, arctable, namespace, length)

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				arctable.GetParent(ctx, namespace, latestRoot)
			}
		})
	}
}

func mustBlock(t *testing.T, parent cid.Cid, arcs map[arcset.Path]cid.Cid) []byte {
	t.Helper()
	raw, err := (lineage.Block{Parent: parent, Arcs: arcs}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Iterator fault injection applies to complete views; lineage uses block Gets.
func completeTestStore(t *testing.T, root cid.Cid) kvstore.KVStore {
	t.Helper()
	db := memory.New()
	table, err := NewArcTable(WithKVStore(db))
	if err != nil {
		t.Fatal(err)
	}
	arcs := arcset.NewSet()
	if err := table.Update(t.Context(), "namespace", root, cid.Undef, arcs); err != nil {
		t.Fatal(err)
	}
	if err := table.CreateSnapshot(t.Context(), "namespace", root, arcs); err != nil {
		t.Fatal(err)
	}
	return db
}
