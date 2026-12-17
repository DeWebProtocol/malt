package versioned

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/keyspace"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	kvbadger "github.com/dewebprotocol/malt-client/storage/kv/badger"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

func TestHeadReplacementKeepsDeltasSnapshotsAndOtherHeads(t *testing.T) {
	db := memory.New()
	table, err := NewArcTable(WithKVStore(db))
	if err != nil {
		t.Fatal(err)
	}
	ns := "heads"
	a, b, c := newTestCID([]byte("a")), newTestCID([]byte("b")), newTestCID([]byte("c"))
	x, y := newTestCID([]byte("x")), newTestCID([]byte("y"))
	for _, update := range []struct {
		root, parent cid.Cid
		values       map[string]cid.Cid
	}{
		{a, cid.Undef, map[string]cid.Cid{"kept": x, "deleted": x}},
		{b, a, map[string]cid.Cid{"changed": y, "deleted": cid.Undef}},
		{c, b, map[string]cid.Cid{"changed": x}},
	} {
		if err := table.Update(t.Context(), ns, update.root, update.parent, testArcSet(t, update.values)); err != nil {
			t.Fatal(err)
		}
	}
	setHead := func(name string, revision uint64, root cid.Cid) {
		t.Helper()
		arcs, err := table.Snapshot(t.Context(), ns, root)
		if err != nil {
			t.Fatal(err)
		}
		if err := table.SetMaterializedHead(t.Context(), ns, name, revision, root, []arctable.RootArcSet{{Root: root, Arcs: arcs}}); err != nil {
			t.Fatal(err)
		}
	}
	original := canonicalRows(t, db, ns, []cid.Cid{a, b, c})
	setHead("main", 1, a)
	setHead("fork", 1, a)
	setHead("main", 2, b)
	if _, err := db.Get(t.Context(), keyspace.CompleteViewKey(ns, a)); err != nil {
		t.Fatal("fork lost complete view", err)
	}
	if err := table.DeleteMaterializedHead(t.Context(), ns, "fork", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get(t.Context(), keyspace.CompleteViewKey(ns, a)); !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatal("unowned old head retained", err)
	}
	arcs, err := table.Snapshot(t.Context(), ns, b)
	if err != nil {
		t.Fatal(err)
	}
	if err := table.CreateSnapshot(t.Context(), ns, b, arcs); err != nil {
		t.Fatal(err)
	}
	setHead("main", 3, c)
	if _, err := db.Get(t.Context(), keyspace.CompleteViewKey(ns, b)); err != nil {
		t.Fatal("explicit snapshot lost", err)
	}
	if err := table.DeleteSnapshot(t.Context(), ns, b); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get(t.Context(), keyspace.CompleteViewKey(ns, b)); !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatal("deleted snapshot retained", err)
	}
	// Delayed updates and releases cannot roll back or resurrect a newer head.
	setHead("main", 2, b)
	if err := table.DeleteMaterializedHead(t.Context(), ns, "main", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get(t.Context(), keyspace.CompleteViewKey(ns, c)); err != nil {
		t.Fatal("stale request removed current head", err)
	}
	if err := table.SetMaterializedHead(t.Context(), ns, "main", 3, b, []arctable.RootArcSet{{Root: b, Arcs: arcs}}); err == nil {
		t.Fatal("same revision accepted another Root")
	}
	if err := table.DeleteMaterializedHead(t.Context(), ns, "main", 4); err != nil {
		t.Fatal(err)
	}
	setHead("main", 3, c)
	if _, err := db.Get(t.Context(), keyspace.CompleteViewKey(ns, c)); !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatal("stale request resurrected deleted head", err)
	}
	if got := canonicalRows(t, db, ns, []cid.Cid{a, b, c}); !reflect.DeepEqual(got, original) {
		t.Fatal("head maintenance changed canonical delta history")
	}
	reopened, err := NewArcTable(WithKVStore(db))
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range []cid.Cid{a, b, c} {
		got, err := reopened.Get(t.Context(), ns, root, "kept")
		if err != nil || !got.Equals(x) {
			t.Fatal("historical inherited value lost", root, got, err)
		}
	}
	if _, err := reopened.Get(t.Context(), ns, b, "deleted"); !errors.Is(err, arcset.ErrNotFound) {
		t.Fatal("historical deletion lost", err)
	}
}

func canonicalRows(t *testing.T, db kvstore.KVStore, ns string, roots []cid.Cid) map[string]string {
	t.Helper()
	result := map[string]string{}
	for _, root := range roots {
		key := keyspace.VersionBlockKey(ns, root)
		value, err := db.Get(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		result[string(key)] = string(value)
	}
	return result
}

func TestHeadReaderLeaseAndCancellation(t *testing.T) {
	db := memory.New()
	table, err := NewArcTable(WithKVStore(db))
	if err != nil {
		t.Fatal(err)
	}
	root := newTestCID([]byte("root"))
	value := newTestCID([]byte("value"))
	arcs := testArcSet(t, map[string]cid.Cid{"a": value, "b": value})
	if err := table.Update(t.Context(), "reader", root, cid.Undef, arcs); err != nil {
		t.Fatal(err)
	}
	if err := table.SetMaterializedHead(t.Context(), "reader", "main", 1, root, []arctable.RootArcSet{{Root: root, Arcs: arcs}}); err != nil {
		t.Fatal(err)
	}
	nextRoot, nextValue := newTestCID([]byte("next-root")), newTestCID([]byte("next-value"))
	nextArcs := testArcSet(t, map[string]cid.Cid{"a": nextValue, "b": nextValue})
	if err := table.Update(t.Context(), "reader", nextRoot, root, nextArcs); err != nil {
		t.Fatal(err)
	}
	iterator := table.Iterate(t.Context(), "reader", root)
	if _, _, ok := iterator.Next(); !ok {
		t.Fatal("empty head iterator")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := table.DeleteMaterializedHead(ctx, "reader", "main", 2); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled replacement acquired reader lease", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- table.SetMaterializedHead(t.Context(), "reader", "main", 2, nextRoot, []arctable.RootArcSet{{Root: nextRoot, Arcs: nextArcs}})
	}()
	select {
	case err := <-done:
		t.Fatal("replacement overtook active reader", err)
	case <-time.After(10 * time.Millisecond):
	}
	if _, _, ok := iterator.Next(); !ok {
		t.Fatal("replacement invalidated iterator")
	}
	iterator.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, err := table.Get(t.Context(), "reader", root, "a"); err != nil || !got.Equals(value) {
		t.Fatal("history lost after reader lease", got, err)
	}
	if got, err := table.Get(t.Context(), "reader", nextRoot, "a"); err != nil || !got.Equals(nextValue) {
		t.Fatal("mutable view did not advance", got, err)
	}
}

// A missed publication can skip several versions. Replay must overwrite only
// their changed paths, commit @current atomically, and leave all other owners
// and canonical history untouched.
func TestMutableHeadCatchupIsAtomicAndWritesOnlyDeltas(t *testing.T) {
	db := &headWriteStore{KVStore: memory.New()}
	table, err := NewArcTable(WithKVStore(db))
	if err != nil {
		t.Fatal(err)
	}
	ns := "catchup"
	a, b, c := newTestCID([]byte("catchup-a")), newTestCID([]byte("catchup-b")), newTestCID([]byte("catchup-c"))
	x, y, z := newTestCID([]byte("x")), newTestCID([]byte("y")), newTestCID([]byte("z"))
	values := map[string]cid.Cid{"changed": x, "removed": x, "@current": x}
	for i := 0; i < 256; i++ {
		values[fmt.Sprintf("kept-%03d", i)] = x
	}
	for _, update := range []struct {
		root, parent cid.Cid
		arcs         map[string]cid.Cid
	}{
		{a, cid.Undef, values},
		{b, a, map[string]cid.Cid{"changed": y, "removed": cid.Undef}},
		{c, b, map[string]cid.Cid{"changed": z, "added": y}},
	} {
		if err := table.Update(t.Context(), ns, update.root, update.parent, testArcSet(t, update.arcs)); err != nil {
			t.Fatal(err)
		}
	}
	setHead := func(table *ArcTable, name string, revision uint64, root cid.Cid) error {
		arcs, err := table.Snapshot(t.Context(), ns, root)
		if err != nil {
			return err
		}
		return table.SetMaterializedHead(t.Context(), ns, name, revision, root, []arctable.RootArcSet{{Root: root, Arcs: arcs}})
	}
	if err := setHead(table, "main", 1, a); err != nil {
		t.Fatal(err)
	}
	if err := setHead(table, "fork", 1, a); err != nil {
		t.Fatal(err)
	}
	arcs, err := table.Snapshot(t.Context(), ns, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := table.CreateSnapshot(t.Context(), ns, a, arcs); err != nil {
		t.Fatal(err)
	}
	original := canonicalRows(t, db, ns, []cid.Cid{a, b, c})
	before, err := table.loadHead(t.Context(), ns, "main")
	if err != nil {
		t.Fatal(err)
	}
	db.fail = true
	if err := setHead(table, "main", 3, c); err == nil {
		t.Fatal("failed commit succeeded")
	}
	state, err := table.MaterializedHeadState(t.Context(), ns, "main")
	if err != nil || state.Revision != 1 || !state.Root.Equals(a) {
		t.Fatalf("failed batch advanced @current: %+v %v", state, err)
	}
	if got, err := db.Get(t.Context(), keyspace.HeadArcKey(ns, "main", before.Views[0].Slot, "changed")); err != nil || !bytes.Equal(got, x.Bytes()) {
		t.Fatalf("failed batch changed view: %x %v", got, err)
	}
	db.fail = false
	db.puts, db.deletes = 0, 0
	reopened, err := NewArcTable(WithKVStore(db))
	if err != nil {
		t.Fatal(err)
	}
	if err := setHead(reopened, "main", 3, c); err != nil {
		t.Fatal(err)
	}
	if db.puts != 2 || db.deletes != 1 {
		t.Fatalf("catchup head row writes = %d puts, %d deletes; want 2 and 1", db.puts, db.deletes)
	}
	after, err := reopened.loadHead(t.Context(), ns, "main")
	if err != nil || after.Views[0].Slot != before.Views[0].Slot || after.Current != c.String() || after.Revision != 3 {
		t.Fatalf("head slot or marker = %+v %v", after, err)
	}
	db.headReads = 0
	for path, target := range map[string]cid.Cid{"changed": z, "added": y, "kept-255": x, "@current": x} {
		if got, err := reopened.Get(t.Context(), ns, c, arcset.Path(path)); err != nil || !got.Equals(target) {
			t.Fatalf("catchup %s = %s %v", path, got, err)
		}
	}
	if _, err := reopened.Get(t.Context(), ns, c, "removed"); !errors.Is(err, arcset.ErrNotFound) {
		t.Fatal("deleted relation survived", err)
	}
	if db.headReads != 0 {
		t.Fatalf("point reads loaded full head manifest %d times", db.headReads)
	}
	if got, err := reopened.Get(t.Context(), ns, a, "changed"); err != nil || !got.Equals(x) {
		t.Fatal("Snapshot changed", got, err)
	}
	if err := reopened.DeleteSnapshot(t.Context(), ns, a); err != nil {
		t.Fatal(err)
	}
	if got, err := reopened.Get(t.Context(), ns, a, "changed"); err != nil || !got.Equals(x) {
		t.Fatal("fork changed with main", got, err)
	}
	if got := canonicalRows(t, db, ns, []cid.Cid{a, b, c}); !reflect.DeepEqual(got, original) {
		t.Fatal("catchup changed canonical history")
	}
	if iter := db.NewIterator(t.Context(), keyspace.CompleteArcPrefix(ns, c), kvstore.PrefixEnd(keyspace.CompleteArcPrefix(ns, c))); iter.Next() {
		iter.Close()
		t.Fatal("head wrote immutable Snapshot rows")
	} else {
		iter.Close()
	}

	// Returning to an old Root does not have a forward delta path. The same
	// mutable slot is reconciled to the target without changing the fork.
	if err := setHead(reopened, "main", 4, a); err != nil {
		t.Fatal(err)
	}
	returned, err := reopened.loadHead(t.Context(), ns, "main")
	if err != nil || returned.Views[0].Slot != before.Views[0].Slot {
		t.Fatal("checkout replaced stable slot", returned, err)
	}
	if got, err := reopened.Get(t.Context(), ns, a, "removed"); err != nil || !got.Equals(x) {
		t.Fatal("checkout omitted restored relation", got, err)
	}
	if _, err := reopened.Get(t.Context(), ns, a, "added"); !errors.Is(err, arcset.ErrNotFound) {
		t.Fatal("checkout retained new relation", err)
	}
}

type headWriteStore struct {
	kvstore.KVStore
	fail          bool
	puts, deletes int
	headReads     int
}

type headWriteBatch struct {
	kvstore.Batch
	owner *headWriteStore
}

func (s *headWriteStore) Get(ctx context.Context, key []byte) ([]byte, error) {
	if kind, _ := keyspace.Classify(key); kind == keyspace.KindMaterializedHead {
		s.headReads++
	}
	return s.KVStore.Get(ctx, key)
}

func (s *headWriteStore) Batch() kvstore.Batch {
	return &headWriteBatch{Batch: s.KVStore.Batch(), owner: s}
}
func (b *headWriteBatch) Put(key, value []byte) error {
	if kind, _ := keyspace.Classify(key); kind == keyspace.KindHeadArc {
		b.owner.puts++
	}
	return b.Batch.Put(key, value)
}
func (b *headWriteBatch) Delete(key []byte) error {
	if kind, _ := keyspace.Classify(key); kind == keyspace.KindHeadArc {
		b.owner.deletes++
	}
	return b.Batch.Delete(key)
}
func (b *headWriteBatch) Commit(ctx context.Context) error {
	if b.owner.fail {
		return errors.New("injected head commit failure")
	}
	return b.Batch.Commit(ctx)
}

func TestHeadDoesNotOverwriteAnAncestorStillReachableInItsGraph(t *testing.T) {
	table, err := NewArcTable(WithKVStore(memory.New()))
	if err != nil {
		t.Fatal(err)
	}
	a, b := newTestCID([]byte("graph-a")), newTestCID([]byte("graph-b"))
	x, y := newTestCID([]byte("graph-x")), newTestCID([]byte("graph-y"))
	for _, u := range []struct {
		root, parent cid.Cid
		value        cid.Cid
	}{{a, cid.Undef, x}, {b, a, y}} {
		if err := table.Update(t.Context(), "graph", u.root, u.parent, testArcSet(t, map[string]cid.Cid{"value": u.value})); err != nil {
			t.Fatal(err)
		}
	}
	aSet, _ := table.Snapshot(t.Context(), "graph", a)
	bSet, _ := table.Snapshot(t.Context(), "graph", b)
	if err := table.SetMaterializedHead(t.Context(), "graph", "main", 1, a, []arctable.RootArcSet{{Root: a, Arcs: aSet}}); err != nil {
		t.Fatal(err)
	}
	if err := table.SetMaterializedHead(t.Context(), "graph", "main", 2, b, []arctable.RootArcSet{{Root: b, Arcs: bSet}, {Root: a, Arcs: aSet}}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct{ root, value cid.Cid }{{a, x}, {b, y}} {
		if got, err := table.Get(t.Context(), "graph", want.root, "value"); err != nil || !got.Equals(want.value) {
			t.Fatal("reachable ancestor overwritten", got, err)
		}
	}
}

func TestBadgerHeadResumesFromDurableCurrentAfterRestart(t *testing.T) {
	path := t.TempDir()
	store, err := kvbadger.New(kvbadger.WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	table, err := NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := newTestCID([]byte("restart-a")), newTestCID([]byte("restart-b")), newTestCID([]byte("restart-c"))
	x, y := newTestCID([]byte("restart-x")), newTestCID([]byte("restart-y"))
	for _, update := range []struct {
		root, parent cid.Cid
		values       map[string]cid.Cid
	}{
		{a, cid.Undef, map[string]cid.Cid{"kept": x, "changed": x}},
		{b, a, map[string]cid.Cid{"changed": y}},
		{c, b, map[string]cid.Cid{"added": y}},
	} {
		if err := table.Update(t.Context(), "restart", update.root, update.parent, testArcSet(t, update.values)); err != nil {
			t.Fatal(err)
		}
	}
	arcs, err := table.Snapshot(t.Context(), "restart", a)
	if err != nil {
		t.Fatal(err)
	}
	if err := table.SetMaterializedHead(t.Context(), "restart", "main", 1, a, []arctable.RootArcSet{{Root: a, Arcs: arcs}}); err != nil {
		t.Fatal(err)
	}
	if err := table.CreateSnapshot(t.Context(), "restart", a, arcs); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = kvbadger.New(kvbadger.WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	table, err = NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}
	state, err := table.MaterializedHeadState(t.Context(), "restart", "main")
	if err != nil || state.Revision != 1 || !state.Root.Equals(a) {
		t.Fatal("lost durable @current", state, err)
	}
	arcs, err = table.Snapshot(t.Context(), "restart", c)
	if err != nil {
		t.Fatal(err)
	}
	if err := table.SetMaterializedHead(t.Context(), "restart", "main", 3, c, []arctable.RootArcSet{{Root: c, Arcs: arcs}}); err != nil {
		t.Fatal(err)
	}
	if got, err := table.Get(t.Context(), "restart", c, "changed"); err != nil || !got.Equals(y) {
		t.Fatal("failed to catch up", got, err)
	}
	if got, err := table.Get(t.Context(), "restart", a, "changed"); err != nil || !got.Equals(x) {
		t.Fatal("durable Snapshot changed", got, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = kvbadger.New(kvbadger.WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	table, err = NewArcTable(WithKVStore(store))
	if err != nil {
		t.Fatal(err)
	}
	state, err = table.MaterializedHeadState(t.Context(), "restart", "main")
	if err != nil || state.Revision != 3 || !state.Root.Equals(c) {
		t.Fatal("catchup marker not durable", state, err)
	}
	if got, err := table.Get(t.Context(), "restart", c, "kept"); err != nil || !got.Equals(x) {
		t.Fatal("complete view not durable", got, err)
	}
}
