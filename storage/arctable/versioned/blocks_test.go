package versioned

import (
	"context"
	"errors"
	"testing"

	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/keyspace"
	"github.com/dewebprotocol/malt-client/storage/arctable/lineage"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

type blockCountingKV struct {
	kvstore.KVStore
	blocks int
	arcs   int
}

func (k *blockCountingKV) Get(ctx context.Context, key []byte) ([]byte, error) {
	kind, _ := keyspace.Classify(key)
	if kind == keyspace.KindVersionBlock {
		k.blocks++
	}
	if kind == keyspace.KindHeadArc {
		k.arcs++
	}
	return k.KVStore.Get(ctx, key)
}

func TestOneBlockPerVersionAndSelectiveHeadReads(t *testing.T) {
	db := memory.New()
	k := &blockCountingKV{KVStore: db}
	table, err := NewArcTable(WithKVStore(k))
	if err != nil {
		t.Fatal(err)
	}
	const ns = "packed"
	a, b, target := newTestCID([]byte("a")), newTestCID([]byte("b")), newTestCID([]byte("target"))
	if err := table.Update(t.Context(), ns, a, cid.Undef, testArcSet(t, map[string]cid.Cid{"keep": target, "delete": target})); err != nil {
		t.Fatal(err)
	}
	if err := table.Update(t.Context(), ns, b, a, testArcSet(t, map[string]cid.Cid{"delete": cid.Undef, "new": target})); err != nil {
		t.Fatal(err)
	}
	it := db.NewIterator(t.Context(), nil, nil)
	count := 0
	for it.Next() {
		if kind, _ := keyspace.Classify(it.Key()); kind != keyspace.KindVersionBlock {
			t.Fatal("non-block historical row")
		}
		if _, err := lineage.Decode(it.Value()); err != nil {
			t.Fatal(err)
		}
		count++
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	it.Close()
	if count != 2 {
		t.Fatalf("got %d rows for two versions", count)
	}
	k.blocks = 0
	got, err := table.BatchGet(t.Context(), ns, b, []arcset.Path{"keep", "delete", "new"})
	if err != nil || len(got) != 2 || k.blocks != 2 {
		t.Fatal(got, k.blocks, err)
	}
	if _, exists := got["delete"]; exists {
		t.Fatal("deleted arc resurrected")
	}
	full, err := table.Snapshot(t.Context(), ns, b)
	if err != nil {
		t.Fatal(err)
	}
	if err := table.SetMaterializedHead(t.Context(), ns, "main", 1, b, []arctable.RootArcSet{{Root: b, Arcs: full}}); err != nil {
		t.Fatal(err)
	}
	k.blocks, k.arcs = 0, 0
	if exists, err := table.HasMaterializedRoot(t.Context(), ns, b); err != nil || !exists {
		t.Fatal("missing placement", err)
	}
	if err := table.Update(t.Context(), ns, b, a, arcset.NewSet()); err != nil {
		t.Fatal("root reuse failed", err)
	}
	if k.blocks != 0 {
		t.Fatal("placement or root reuse decoded a block")
	}
	if got, err := table.Get(t.Context(), ns, b, "keep"); err != nil || !got.Equals(target) {
		t.Fatal(got, err)
	}
	if k.blocks != 0 || k.arcs != 1 {
		t.Fatalf("Head point read: blocks=%d arcs=%d", k.blocks, k.arcs)
	}
	// A complete view remains independent even if canonical history is unavailable.
	if err := db.Put(t.Context(), keyspace.VersionBlockKey(ns, b), []byte("corrupt")); err != nil {
		t.Fatal(err)
	}
	if _, err := table.Get(t.Context(), ns, b, "keep"); err != nil {
		t.Fatal(err)
	}
	if exists, err := table.HasMaterializedRoot(t.Context(), ns, b); err != nil || !exists {
		t.Fatal("placement hint must only check block presence", err)
	}
	if err := table.DeleteMaterializedHead(t.Context(), ns, "main", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := table.Get(t.Context(), ns, b, "keep"); err == nil || errors.Is(err, arcset.ErrNotFound) {
		t.Fatal("corrupt history was silently accepted", err)
	}
}

func TestFailedBlockCommitDoesNotMaterializeVersion(t *testing.T) {
	db := &headWriteStore{KVStore: memory.New()}
	table, err := NewArcTable(WithKVStore(db))
	if err != nil {
		t.Fatal(err)
	}
	parent, root := newTestCID([]byte("parent")), newTestCID([]byte("failed-child"))
	arcs := testArcSet(t, map[string]cid.Cid{"a": parent})
	if err := table.Update(t.Context(), "failed-block", parent, cid.Undef, arcs); err != nil {
		t.Fatal(err)
	}
	db.fail = true
	if err := table.Update(t.Context(), "failed-block", root, parent, arcs); err == nil {
		t.Fatal("failed commit succeeded")
	}
	if exists, err := table.HasMaterializedRoot(t.Context(), "failed-block", root); err != nil || exists {
		t.Fatal("failed commit published a version", exists, err)
	}
	if got, err := table.Get(t.Context(), "failed-block", parent, "a"); err != nil || !got.Equals(parent) {
		t.Fatal("failed commit changed its parent", got, err)
	}
	db.fail = false
	if err := table.Update(t.Context(), "failed-block", root, parent, arcs); err != nil {
		t.Fatal("retry failed", err)
	}
}
