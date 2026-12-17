package versioned

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/packed"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

func TestPackedHeadPublicationRecoveryAndLastOwner(t *testing.T) {
	ctx := t.Context()
	const ns = "packed"
	history := memory.New()
	index := &headWriteStore{KVStore: memory.New()}
	dir := t.TempDir()
	open := func() *ArcTable {
		files, err := packed.OpenFiles(dir)
		if err != nil {
			t.Fatal(err)
		}
		table, err := NewArcTable(WithKVStore(history), WithScopeStorage(ns, index, files))
		if err != nil {
			t.Fatal(err)
		}
		if err := table.RecoverPacked(ctx); err != nil {
			t.Fatal(err)
		}
		return table
	}
	table := open()
	a, b := newTestCID([]byte("a")), newTestCID([]byte("b"))
	x, y := newTestCID([]byte("x")), newTestCID([]byte("y"))
	aset := testArcSet(t, map[string]cid.Cid{"first": x})
	bset := testArcSet(t, map[string]cid.Cid{"first": x, "second": y})
	if err := table.Update(ctx, ns, a, cid.Undef, aset); err != nil {
		t.Fatal(err)
	}
	if err := table.Update(ctx, ns, b, a, testArcSet(t, map[string]cid.Cid{"second": y})); err != nil {
		t.Fatal(err)
	}
	original, err := history.Get(ctx, a.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	set := func(name string, rev uint64, root cid.Cid) error {
		arcs := aset
		if root.Equals(b) {
			arcs = bset
		}
		return table.SetMaterializedHead(ctx, ns, name, rev, root, []arctable.RootArcSet{{Root: root, Arcs: arcs}})
	}
	exists := func(root cid.Cid, want bool) {
		t.Helper()
		_, err := os.Stat(filepath.Join(dir, root.String()))
		if (want && err != nil) || (!want && !errors.Is(err, os.ErrNotExist)) {
			t.Fatalf("file %s want present %t: %v", root, want, err)
		}
	}
	if err := set("main", 1, a); err != nil {
		t.Fatal(err)
	}
	if err := table.CreateSnapshot(ctx, ns, a, aset); err != nil {
		t.Fatal(err)
	}
	if err := set("tag", 1, a); err != nil {
		t.Fatal(err)
	}
	index.fail = true
	if err := set("main", 2, b); err == nil {
		t.Fatal("failed HEAD commit acknowledged")
	}
	exists(a, true)
	exists(b, true)
	// Emulate process loss before the new index: the old HEAD and its owners
	// survive and the unreferenced new file is reclaimed on open.
	index.fail = false
	table = open()
	exists(b, false)
	state, err := table.MaterializedHeadState(ctx, ns, "main")
	if err != nil || state.Revision != 1 || !state.Root.Equals(a) {
		t.Fatal(state, err)
	}
	if err := set("main", 2, b); err != nil {
		t.Fatal(err)
	}
	if err := table.DeleteSnapshot(ctx, ns, a); err != nil {
		t.Fatal(err)
	}
	exists(a, true)
	it := table.Iterate(ctx, ns, a)
	held, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	if err := table.DeleteMaterializedHead(held, ns, "tag", 2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if p, v, ok := it.Next(); !ok || p != "first" || !v.Equals(x) {
		t.Fatal("reader lost previous view", p, v)
	}
	it.Close()
	if err := table.DeleteMaterializedHead(ctx, ns, "tag", 2); err != nil {
		t.Fatal(err)
	}
	exists(a, false)
	exists(b, true)
	if err := table.Update(ctx, ns, a, b, aset); err != nil {
		t.Fatal(err)
	}
	now, err := history.Get(ctx, a.Bytes())
	if err != nil || !bytes.Equal(now, original) {
		t.Fatal("checkout rewrote original lineage", err)
	}
	if v, err := table.Get(ctx, ns, a, "first"); err != nil || !v.Equals(x) {
		t.Fatal("historical lookup", v, err)
	}
	// A missing derived file can be reconstructed through inherited relations.
	if err := os.Remove(filepath.Join(dir, b.String())); err != nil {
		t.Fatal(err)
	}
	if v, err := table.Get(ctx, ns, b, "first"); err != nil || !v.Equals(x) {
		t.Fatal("lineage fallback", v, err)
	}
}

type uncertainIndex struct {
	kvstore.KVStore
	uncertain  bool
	failCommit bool // fail after the next successful atomic publication
}
type uncertainBatch struct {
	kvstore.Batch
	index *uncertainIndex
}

func (s *uncertainIndex) Batch() kvstore.Batch { return &uncertainBatch{s.KVStore.Batch(), s} }
func (s *uncertainIndex) ConfirmDurable(ctx context.Context) error {
	if s.uncertain {
		return errors.New("directory sync failed")
	}
	return ctx.Err()
}
func (b *uncertainBatch) Commit(ctx context.Context) error {
	if err := b.Batch.Commit(ctx); err != nil {
		return err
	}
	if b.index.failCommit {
		b.index.uncertain = true
		b.index.failCommit = false
	}
	return b.index.ConfirmDurable(ctx)
}

func TestPackedRecoveryWaitsForDurableOwnerIndex(t *testing.T) {
	ctx := t.Context()
	const ns = "uncertain"
	files := memory.New()
	index := &uncertainIndex{KVStore: memory.New()}
	table, err := NewArcTable(WithKVStore(memory.New()), WithScopeStorage(ns, index, packed.KV{Store: files}))
	if err != nil {
		t.Fatal(err)
	}
	a, b := newTestCID([]byte("a")), newTestCID([]byte("b"))
	set := func(root cid.Cid, rev uint64) error {
		arcs := testArcSet(t, map[string]cid.Cid{"x": root})
		if err := table.Update(ctx, ns, root, cid.Undef, arcs); err != nil {
			return err
		}
		return table.SetMaterializedHead(ctx, ns, "main", rev, root, []arctable.RootArcSet{{Root: root, Arcs: arcs}})
	}
	if err := set(a, 1); err != nil {
		t.Fatal(err)
	}
	index.failCommit = true
	if err := set(b, 2); err == nil {
		t.Fatal("uncertain HEAD was acknowledged")
	}
	if _, err := table.MaterializedHeadState(ctx, ns, "main"); err == nil {
		t.Fatal("retry acknowledged an unsynced HEAD")
	}
	for _, root := range []cid.Cid{a, b} {
		if yes, err := files.Has(ctx, root.Bytes()); err != nil || !yes {
			t.Fatal("unsynced HEAD lost a file", root, err)
		}
	}
	index.uncertain = false
	head, err := table.MaterializedHeadState(ctx, ns, "main")
	if err != nil || head.Revision != 2 || !head.Root.Equals(b) {
		t.Fatal(head, err)
	}
	if yes, err := files.Has(ctx, a.Bytes()); err != nil || yes {
		t.Fatal("orphan survived successful repair", err)
	}
}

type failingPackedDelete struct {
	packed.Store
	err, syncErr error
	removed      bool
}

func (s *failingPackedDelete) Delete(ctx context.Context, root cid.Cid) error {
	if s.err != nil {
		return s.err
	}
	if err := s.Store.Delete(ctx, root); err != nil {
		return err
	}
	s.removed = true
	return s.ConfirmDurable(ctx)
}

func (s *failingPackedDelete) ConfirmDurable(ctx context.Context) error {
	if s.removed && s.syncErr != nil {
		return s.syncErr
	}
	return s.Store.ConfirmDurable(ctx)
}

func TestPeerRetriesPackedDeletionAfterHeadCommit(t *testing.T) {
	ctx := t.Context()
	const ns = "peer cleanup"
	history, index := memory.New(), memory.New()
	files, err := packed.OpenFiles(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := &failingPackedDelete{Store: files}
	open := func() *ArcTable {
		table, err := NewArcTable(WithKVStore(history), WithScopeStorage(ns, index, store))
		if err != nil {
			t.Fatal(err)
		}
		return table
	}
	a, b := open(), open()
	root := newTestCID([]byte("root"))
	arcs := testArcSet(t, map[string]cid.Cid{"item": root})
	if err := a.Update(ctx, ns, root, cid.Undef, arcs); err != nil {
		t.Fatal(err)
	}
	if err := a.SetMaterializedHead(ctx, ns, "main", 1, root, []arctable.RootArcSet{{Root: root, Arcs: arcs}}); err != nil {
		t.Fatal(err)
	}
	store.err = errors.New("packed delete failed")
	if err := a.DeleteMaterializedHead(ctx, ns, "main", 2); !errors.Is(err, store.err) {
		t.Fatal("first release", err)
	}
	if err := b.DeleteMaterializedHead(ctx, ns, "main", 2); !errors.Is(err, store.err) {
		t.Fatal("peer acknowledged an outstanding deletion", err)
	}
	store.err = nil
	store.syncErr = errors.New("packed directory sync failed")
	if err := b.DeleteMaterializedHead(ctx, ns, "main", 2); !errors.Is(err, store.syncErr) {
		t.Fatal("unlink without directory sync", err)
	}
	if err := a.DeleteMaterializedHead(ctx, ns, "main", 2); !errors.Is(err, store.syncErr) {
		t.Fatal("peer acknowledged an undurable unlink", err)
	}
	store.syncErr = nil
	if err := b.DeleteMaterializedHead(ctx, ns, "main", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := files.Get(ctx, root); !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatal("orphan survived peer retry", err)
	}
}

func TestPeerHandleCannotAcknowledgeUncertainHead(t *testing.T) {
	ctx := t.Context()
	const ns = "shared handles"
	history, packedKV := memory.New(), memory.New()
	index := &uncertainIndex{KVStore: memory.New()}
	open := func() *ArcTable {
		table, err := NewArcTable(WithKVStore(history), WithScopeStorage(ns, index, packed.KV{Store: packedKV}))
		if err != nil {
			t.Fatal(err)
		}
		return table
	}
	a, b := open(), open()
	root := newTestCID([]byte("first"))
	arcs := testArcSet(t, map[string]cid.Cid{"entry": root})
	if err := a.Update(ctx, ns, root, cid.Undef, arcs); err != nil {
		t.Fatal(err)
	}
	index.failCommit = true
	if err := a.SetMaterializedHead(ctx, ns, "main", 1, root, []arctable.RootArcSet{{Root: root, Arcs: arcs}}); err == nil {
		t.Fatal("uncertain writer succeeded")
	}
	if _, err := b.MaterializedHeadState(ctx, ns, "main"); err == nil {
		t.Fatal("second handle acknowledged an uncertain index")
	}
	index.uncertain = false
	if got, err := b.MaterializedHeadState(ctx, ns, "main"); err != nil || got.Revision != 1 {
		t.Fatal(got, err)
	}
}

func TestScopedLineageMustBeDurableBeforeReuseOrPublication(t *testing.T) {
	ctx := t.Context()
	const ns = "uncertain lineage"
	history := &uncertainIndex{KVStore: memory.New()}
	index := memory.New()
	files := memory.New()
	table, err := NewArcTable(WithKVStore(history), WithScopeStorage(ns, index, packed.KV{Store: files}))
	if err != nil {
		t.Fatal(err)
	}
	root := newTestCID([]byte("root"))
	arcs := testArcSet(t, map[string]cid.Cid{"binding": root})
	history.uncertain = true
	if err := table.Update(ctx, ns, root, cid.Undef, arcs); err == nil {
		t.Fatal("unsynced write acknowledged")
	}
	if ok, err := history.Has(ctx, root.Bytes()); err != nil || !ok {
		t.Fatal("fixture must expose the uncertain Root", err)
	}
	if err := table.Update(ctx, ns, root, cid.Undef, arcs); err == nil {
		t.Fatal("unsynced retry acknowledged")
	}
	if err := table.CreateSnapshot(ctx, ns, root, arcs); err == nil {
		t.Fatal("published a pin before lineage confirmation")
	}
	sets := []arctable.RootArcSet{{Root: root, Arcs: arcs}}
	if err := table.SetMaterializedHead(ctx, ns, "branch", 1, root, sets); err == nil {
		t.Fatal("published a HEAD before lineage confirmation")
	}
	if ok, err := files.Has(ctx, root.Bytes()); err != nil || ok {
		t.Fatal("view installed before history", err)
	}
	history.uncertain = false
	if err := table.SetMaterializedHead(ctx, ns, "branch", 1, root, sets); err != nil {
		t.Fatal(err)
	}
}

func TestUncertainHeadWithOnlyLargeSlots(t *testing.T) {
	ctx := t.Context()
	const ns = "slots"
	index := &uncertainIndex{KVStore: memory.New()}
	table, err := NewArcTable(WithKVStore(memory.New()), WithScopeStorage(ns, index, packed.KV{Store: memory.New()}))
	if err != nil {
		t.Fatal(err)
	}
	root := newTestCID([]byte("large"))
	rows := make(map[string]cid.Cid)
	for i := 0; i <= maxPackedBindings; i++ {
		rows[fmt.Sprint(i)] = root
	}
	arcs := testArcSet(t, rows)
	if err := table.Update(ctx, ns, root, cid.Undef, arcs); err != nil {
		t.Fatal(err)
	}
	index.failCommit = true
	if err := table.SetMaterializedHead(ctx, ns, "branch", 1, root, []arctable.RootArcSet{{Root: root, Arcs: arcs}}); err == nil {
		t.Fatal("uncertain revision acknowledged")
	}
	if _, err := table.MaterializedHeadState(ctx, ns, "branch"); err == nil {
		t.Fatal("uncertain retry through large slots")
	}
	index.uncertain = false
	if state, err := table.MaterializedHeadState(ctx, ns, "branch"); err != nil || state.Revision != 1 {
		t.Fatal(state, err)
	}
}

func TestPackedAndIncrementalViewsCrossThreshold(t *testing.T) {
	ctx := t.Context()
	const ns = "threshold"
	index := &headWriteStore{KVStore: memory.New()}
	files := memory.New()
	table, err := NewArcTable(WithKVStore(memory.New()), WithScopeStorage(ns, index, packed.KV{Store: files}))
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]cid.Cid{}
	x, y := newTestCID([]byte("x")), newTestCID([]byte("y"))
	for i := 0; i < maxPackedBindings; i++ {
		rows[fmt.Sprint(i)] = x
	}
	var parent cid.Cid
	install := func(label string, changes map[string]cid.Cid, rev uint64, packed bool, writes int) {
		t.Helper()
		root := newTestCID([]byte(label))
		if err := table.Update(ctx, ns, root, parent, testArcSet(t, changes)); err != nil {
			t.Fatal(err)
		}
		for p, v := range changes {
			if v.Defined() {
				rows[p] = v
			} else {
				delete(rows, p)
			}
		}
		index.puts = 0
		if err := table.SetMaterializedHead(ctx, ns, "main", rev, root, []arctable.RootArcSet{{Root: root, Arcs: testArcSet(t, rows)}}); err != nil {
			t.Fatal(err)
		}
		got, err := files.Has(ctx, root.Bytes())
		if err != nil || got != packed || index.puts != writes {
			t.Fatalf("%s packed=%t row puts=%d want %t,%d err=%v", label, got, index.puts, packed, writes, err)
		}
		for p, want := range rows {
			v, err := table.Get(ctx, ns, root, arcset.Path(p))
			if err != nil || !v.Equals(want) {
				t.Fatal(p, v, err)
			}
		}
		parent = root
	}
	install("small", rows, 1, true, 0)
	install("large", map[string]cid.Cid{"extra": x}, 2, false, maxPackedBindings+1)
	install("large update", map[string]cid.Cid{"extra": y}, 3, false, 1)
	install("small again", map[string]cid.Cid{"extra": cid.Undef}, 4, true, 0)
	if index.deletes != maxPackedBindings+1 {
		t.Fatalf("retired slot left rows: deletes=%d", index.deletes)
	}
	// Even one long encoded label can exceed the packed byte budget.
	largeKey := strings.Repeat("z", packed.MaxBytes)
	single := testArcSet(t, map[string]cid.Cid{largeKey: x})
	root := newTestCID([]byte("over byte limit"))
	if err := table.Update(ctx, ns, root, cid.Undef, single); err != nil {
		t.Fatal(err)
	}
	if err := table.SetMaterializedHead(ctx, ns, "bytes", 1, root, []arctable.RootArcSet{{Root: root, Arcs: single}}); err != nil {
		t.Fatal(err)
	}
	if yes, err := files.Has(ctx, root.Bytes()); err != nil || yes {
		t.Fatal("over-size view packed", err)
	}
}
