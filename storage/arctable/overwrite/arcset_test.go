package overwrite

import (
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
	"testing"
)

func testArcSet(t testing.TB, arcs map[string]cid.Cid) arcset.ArcSet {
	t.Helper()
	set, err := arcset.NewArcSet(arcs)
	if err != nil {
		t.Fatal(err)
	}
	return set
}
