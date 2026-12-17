package versioned

import (
	"fmt"
	"strings"
	"testing"

	kvbadger "github.com/dewebprotocol/malt-client/storage/kv/badger"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

// A repository-wide directory move contributes both deletions and insertions
// to one immutable version, even when every file body remains unchanged.
func TestBadgerLargeDirectoryMoveAndSnapshotSurviveRestart(t *testing.T) {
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
	const count = 27592
	const namespace = "large-directory-move"
	base := strings.Repeat("directory/", 20)
	oldPath := func(i int) arcset.Path { return arcset.Path(fmt.Sprintf("old/%sfile-%06d", base, i)) }
	newPath := func(i int) arcset.Path { return arcset.Path(fmt.Sprintf("new/%sfile-%06d", base, i)) }
	parent, root, target := newTestCID([]byte("before-move")), newTestCID([]byte("after-move")), newTestCID([]byte("unchanged-file"))
	oldRows := make(map[arcset.Path]cid.Cid, count)
	delta := make(map[arcset.Path]cid.Cid, 2*count)
	for i := range count {
		oldRows[oldPath(i)] = target
		delta[oldPath(i)] = cid.Undef
		delta[newPath(i)] = target
	}
	oldArcs, err := arcset.NewArcSetFromPaths(oldRows)
	if err != nil {
		t.Fatal(err)
	}
	if err := table.Update(t.Context(), namespace, parent, cid.Undef, oldArcs); err != nil {
		t.Fatal(err)
	}
	changes, err := arcset.NewArcSetFromPaths(delta)
	if err != nil {
		t.Fatal(err)
	}
	if err := table.Update(t.Context(), namespace, root, parent, changes); err != nil {
		t.Fatalf("directory move: %v", err)
	}
	for _, snapshot := range []bool{false, true} {
		if snapshot {
			snapshot, err := table.Snapshot(t.Context(), namespace, root)
			if err != nil || snapshot.Len() != count {
				t.Fatalf("snapshot: %v", err)
			}
			if err := table.CreateSnapshot(t.Context(), namespace, root, snapshot); err != nil {
				t.Fatalf("snapshot: %v", err)
			}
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
		for _, selected := range []cid.Cid{parent, root} {
			materialized, err := table.HasMaterializedRoot(t.Context(), namespace, selected)
			if err != nil || !materialized {
				t.Fatalf("materialized %s: %v, %v", selected, materialized, err)
			}
			snapshot, err := table.Snapshot(t.Context(), namespace, selected)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := arcset.ToPathMap(snapshot)
			if err != nil || len(rows) != count {
				t.Fatalf("rows=%d, want=%d, err=%v", len(rows), count, err)
			}
			for i := range count {
				key := oldPath(i)
				if selected.Equals(root) {
					key = newPath(i)
				}
				if !rows[key].Equals(target) {
					t.Fatalf("wrong retained target at %s", key)
				}
			}
		}
	}
}
