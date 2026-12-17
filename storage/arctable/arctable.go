// Package arctable defines the Explicit Arc Table interface and implementations.
// ArcTable is an internal component for fast lookup of arc targets.
// It provides NO correctness guarantee; verification belongs to the semantic
// layer and its commitment backend.
package arctable

import (
	"context"
	"errors"

	"github.com/dewebprotocol/malt-client/storage/arctable/bloom"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

// IsNotFound checks if an error represents an arc-not-found condition.
// It covers both arctable and arcset not-found errors.
func IsNotFound(err error) bool {
	return errors.Is(err, arcset.ErrNotFound)
}

// WorkBudget bounds physical ArcTable snapshot reads. Implementations must pass
// it through to every underlying KV read required to build the snapshot.
type WorkBudget interface {
	Spend(uint64) error
}

// ArcTable (Explicit Arc Table) stores arc entries for fast lookup.
// It maps (namespace, path) -> target CID.
// namespace provides namespace isolation for different graphs.
// Both versioned and non-versioned implementations share this interface.
type ArcTable interface {
	// Get retrieves the target CID for (namespace, root, path).
	// namespace is the namespace for the arc set.
	// For overwrite ArcTable: root is optional (cid.Undef skips validation).
	// For versioned ArcTable: root is the version to start the chain lookup.
	// Returns ErrNotFound if not found.
	Get(ctx context.Context, namespace string, root cid.Cid, path arcset.Path) (cid.Cid, error)

	// BatchGet retrieves multiple target CIDs in a single operation.
	// Returns a map of path -> CID for paths that were found.
	// Paths not found are omitted from the result map (no error).
	BatchGet(ctx context.Context, namespace string, root cid.Cid, paths []arcset.Path) (map[arcset.Path]cid.Cid, error)

	// Update stores arc entries with a new commitment root.
	// namespace is the namespace for the arc set.
	// For overwrite ArcTable: oldRoot mappings are invalidated, data is overwritten.
	// For versioned ArcTable: newRoot stores parentRoot and the delta in one immutable block.
	// Use cid.Undef for oldRoot/parentRoot for the first version.
	// If a target CID is cid.Undef, the corresponding arc is deleted.
	Update(ctx context.Context, namespace string, newRoot, oldRoot cid.Cid, arcs arcset.ArcSet) error

	// Snapshot returns an immutable snapshot of all arcs for a given root.
	// The snapshot preloads all data into memory, suitable for random access.
	// For overwrite ArcTable: root is optional (cid.Undef skips validation).
	// For versioned ArcTable: includes all ancestor arcs via the parent chain.
	Snapshot(ctx context.Context, namespace string, root cid.Cid) (arcset.ArcSet, error)

	// SnapshotWithWorkBudget is Snapshot with a mandatory physical-read budget.
	// Implementations must fail when the budget is exhausted and must not fall
	// back to an unbudgeted snapshot.
	SnapshotWithWorkBudget(ctx context.Context, namespace string, root cid.Cid, budget WorkBudget) (arcset.ArcSet, error)

	// Iterate returns a streaming iterator over arcs for a given root.
	// For overwrite ArcTable: root is optional (cid.Undef skips validation).
	// For versioned ArcTable: root is the version to iterate (walks the parent chain).
	// Caller must call Close() on the iterator when done.
	Iterate(ctx context.Context, namespace string, root cid.Cid) arcset.Iterator

	// Close releases resources.
	Close() error
}

// BranchingArcTable may be implemented by ArcTable backends that preserve
// multiple concurrent children from the same parent root.
//
// Writers can skip stale-root guards for backends that report support for
// concurrent branches.
type BranchingArcTable interface {
	SupportsConcurrentBranches() bool
}

// SnapshotArcTable retains complete root-relative views explicitly selected by
// the application. Creating or deleting a snapshot never rewrites history.
type SnapshotArcTable interface {
	CreateSnapshot(context.Context, string, cid.Cid, arcset.ArcSet) error
	DeleteSnapshot(context.Context, string, cid.Cid) error
}

// RootArcSet is a complete view of one immutable Root, not a delta.
type RootArcSet struct {
	Root cid.Cid
	Arcs arcset.ArcSet
}

// HeadState is the durable progress marker of a named mutable view. An undefined
// Root with a positive Revision is a release tombstone.
type HeadState struct {
	Root     cid.Cid
	Revision uint64
}

// HeadArcTable maintains mutable complete views for named application heads.
// Revisions increase monotonically. Older requests cannot replace a newer head;
// the same revision must identify the same Root. Root and reachable views change
// in one atomic batch. Forward updates overwrite only changed relations using
// canonical deltas. Historical deltas remain independently recoverable.
type HeadArcTable interface {
	MaterializedHeadState(context.Context, string, string) (HeadState, error)
	SetMaterializedHead(context.Context, string, string, uint64, cid.Cid, []RootArcSet) error
	DeleteMaterializedHead(context.Context, string, string, uint64) error
}

// LineageReader exposes the original storage ancestry. This
// ancestry is independent of published Bucket history and client trust.
type LineageReader interface {
	GetParent(context.Context, string, cid.Cid) (cid.Cid, error)
}

// MaterializedRootIndex reports whether one semantic map root has durable
// ArcTable state in a namespace without reconstructing its complete ArcSet.
// It is a placement/ownership hint only; callers still generate and verify
// operation-specific proof material for every read.
type MaterializedRootIndex interface {
	HasMaterializedRoot(context.Context, string, cid.Cid) (bool, error)
}

// NamespaceCreator is an optional interface for ArcTable implementations
// that support creating namespaces with custom bloom filter configuration.
type NamespaceCreator interface {
	// CreateNamespace creates a new namespace with custom bloom configuration.
	// If cfg is nil, default configuration is used.
	CreateNamespace(ctx context.Context, namespace string, cfg *bloom.NamespaceConfig) error
}
