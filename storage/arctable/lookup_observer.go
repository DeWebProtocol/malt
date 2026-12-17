package arctable

import (
	"context"
	"sort"

	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

// LookupTermination describes how a request-scoped ArcTable lookup stopped.
// These events are diagnostic observations, not authentication evidence.
type LookupTermination string

const (
	LookupHit       LookupTermination = "hit"
	LookupTombstone LookupTermination = "tombstone"
	LookupMiss      LookupTermination = "miss"
	LookupBloomMiss LookupTermination = "bloom_miss"
)

// LookupObserver is an optional request-scoped instrumentation hook. ArcTable
// implementations report the versions and parent reads they actually execute;
// configured lineage depth must never be substituted for these events.
type LookupObserver interface {
	ObserveVersion(version cid.Cid, activePaths []arcset.Path)
	ObserveParentRead(version, parent cid.Cid, found bool)
	ObserveTermination(path arcset.Path, version cid.Cid, age int, reason LookupTermination)
}

type lookupObserverContextKey struct{}

// WithLookupObserver attaches evaluator-only request instrumentation without
// changing the ArcTable interface or enabling process-global mutable metrics.
func WithLookupObserver(ctx context.Context, observer LookupObserver) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, lookupObserverContextKey{}, observer)
}

// ObserveLookupVersion reports one version that the implementation actually
// examines. Paths are canonicalized, deduplicated, and sorted before they
// cross the observer boundary.
func ObserveLookupVersion(ctx context.Context, version cid.Cid, paths []arcset.Path) {
	observer, _ := ctx.Value(lookupObserverContextKey{}).(LookupObserver)
	if observer == nil {
		return
	}
	unique := make(map[string]arcset.Path, len(paths))
	for _, path := range paths {
		canonical := arcset.CanonicalizePath(path.String())
		unique[canonical.String()] = canonical
	}
	ordered := make([]arcset.Path, 0, len(unique))
	for _, path := range unique {
		ordered = append(ordered, path)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].String() < ordered[j].String() })
	observer.ObserveVersion(version, ordered)
}

// ObserveLookupParentRead reports consumption of a stored parent field when
// resolving ancestry, including a field already loaded with a lineage block.
// It is not an additional KV read. Only found=true represents a lineage jump.
func ObserveLookupParentRead(ctx context.Context, version, parent cid.Cid, found bool) {
	observer, _ := ctx.Value(lookupObserverContextKey{}).(LookupObserver)
	if observer != nil {
		observer.ObserveParentRead(version, parent, found)
	}
}

// ObserveLookupTermination reports the per-path terminal record observed by
// the implementation. Age is the number of parent edges from the query head.
func ObserveLookupTermination(ctx context.Context, path arcset.Path, version cid.Cid, age int, reason LookupTermination) {
	observer, _ := ctx.Value(lookupObserverContextKey{}).(LookupObserver)
	if observer != nil {
		observer.ObserveTermination(arcset.CanonicalizePath(path.String()), version, age, reason)
	}
}
