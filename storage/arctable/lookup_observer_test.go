package arctable

import (
	"testing"

	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

func TestLookupObserverCanonicalizesActivePathsAndRemainsRequestScoped(t *testing.T) {
	observer := &recordingLookupObserver{}
	ctx := WithLookupObserver(t.Context(), observer)
	ObserveLookupVersion(ctx, cid.Undef, []arcset.Path{"b", "a", "a"})
	ObserveLookupParentRead(ctx, cid.Undef, cid.Undef, false)
	ObserveLookupTermination(ctx, "a", cid.Undef, 2, LookupMiss)
	ObserveLookupVersion(t.Context(), cid.Undef, []arcset.Path{"unobserved"})
	if len(observer.paths) != 2 || observer.paths[0] != "a" || observer.paths[1] != "b" {
		t.Fatalf("active paths = %v", observer.paths)
	}
	if observer.parentReads != 1 || observer.reason != LookupMiss || observer.age != 2 {
		t.Fatalf("observer = %#v", observer)
	}
}

type recordingLookupObserver struct {
	paths       []string
	parentReads int
	reason      LookupTermination
	age         int
}

func (o *recordingLookupObserver) ObserveVersion(_ cid.Cid, paths []arcset.Path) {
	for _, path := range paths {
		o.paths = append(o.paths, path.String())
	}
}

func (o *recordingLookupObserver) ObserveParentRead(cid.Cid, cid.Cid, bool) {
	o.parentReads++
}

func (o *recordingLookupObserver) ObserveTermination(_ arcset.Path, _ cid.Cid, age int, reason LookupTermination) {
	o.age = age
	o.reason = reason
}
