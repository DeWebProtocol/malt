package versioned

import (
	"context"
	"fmt"
	"testing"

	kv "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

type parentReadCounter struct {
	kv.KVStore
	reads int
}

func (s *parentReadCounter) Get(ctx context.Context, key []byte) ([]byte, error) {
	s.reads++
	return s.KVStore.Get(ctx, key)
}

func TestCommittedParentUpdatesDoNotScanHistory(t *testing.T) {
	db := &parentReadCounter{KVStore: memory.New()}
	table, err := NewArcTable(WithKVStore(db), WithMaterializedParents())
	if err != nil {
		t.Fatal(err)
	}
	previous := cid.Undef
	for i := 0; i < 1000; i++ {
		root, err := (cid.Prefix{Version: 1, Codec: cid.Raw, MhType: mh.SHA2_256, MhLength: -1}).Sum([]byte(fmt.Sprint(i)))
		if err != nil {
			t.Fatal(err)
		}
		arcs, err := arcset.NewArcSetFromPaths(map[arcset.Path]cid.Cid{"a": root})
		if err != nil {
			t.Fatal(err)
		}
		db.reads = 0
		if err := table.Update(t.Context(), "strict", root, previous, arcs); err != nil {
			t.Fatal(err)
		}
		if db.reads > 5 {
			t.Fatalf("update %d scanned %d ancestor keys", i, db.reads)
		}
		previous = root
	}
	arcs, _ := arcset.NewArcSetFromPaths(map[arcset.Path]cid.Cid{"b": previous})
	missing := cid.MustParse("bafkqaaa")
	root, _ := (cid.Prefix{Version: 1, Codec: cid.Raw, MhType: mh.SHA2_256, MhLength: -1}).Sum([]byte("child"))
	if err := table.Update(t.Context(), "strict", root, missing, arcs); err == nil {
		t.Fatal("uncommitted parent accepted")
	}
	if present, _ := table.HasMaterializedRoot(t.Context(), "strict", root); present {
		t.Fatal("rejected child persisted")
	}
}
