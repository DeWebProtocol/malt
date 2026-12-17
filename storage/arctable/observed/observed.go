// Package observed decorates an ArcTable with process-local operation metrics.
package observed

import (
	"context"
	"fmt"
	"sync"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/bloom"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

type ArcTable struct {
	next     arctable.ArcTable
	recorder *observability.Recorder
}

func New(next arctable.ArcTable, recorder *observability.Recorder) *ArcTable {
	return &ArcTable{next: next, recorder: recorder}
}

type relationLookupKey struct{}

// ForRelations separates application-label lookup from authentication-node
// materialization accounting while preserving aggregate ArcTable counters.
func ForRelations(ctx context.Context) context.Context {
	return context.WithValue(ctx, relationLookupKey{}, true)
}

func (a *ArcTable) Get(ctx context.Context, namespace string, root cid.Cid, path arcset.Path) (cid.Cid, error) {
	phase := observability.PhaseArcTableLookup
	if relation, _ := ctx.Value(relationLookupKey{}).(bool); relation {
		phase = observability.PhaseRelationLookup
	}
	finish := observability.Start(ctx, phase)
	value, err := a.next.Get(ctx, namespace, root, path)
	finish(1, 1, uint64(len(value.Bytes())))
	metricErr := err
	if arctable.IsNotFound(err) {
		metricErr = nil
	}
	a.recorder.ObserveArcTable(observability.ArcGet, metricErr)
	return value, err
}

func (a *ArcTable) BatchGet(ctx context.Context, namespace string, root cid.Cid, paths []arcset.Path) (map[arcset.Path]cid.Cid, error) {
	finish := observability.Start(ctx, observability.PhaseArcTableLookup)
	values, err := a.next.BatchGet(ctx, namespace, root, paths)
	var bytes uint64
	if observability.Enabled(ctx) {
		for _, value := range values {
			bytes += uint64(len(value.Bytes()))
		}
	}
	finish(1, uint64(len(paths)), bytes)
	a.recorder.ObserveArcTable(observability.ArcBatchGet, err)
	return values, err
}

func (a *ArcTable) Update(ctx context.Context, namespace string, newRoot, oldRoot cid.Cid, arcs arcset.ArcSet) error {
	err := a.next.Update(ctx, namespace, newRoot, oldRoot, arcs)
	a.recorder.ObserveArcTable(observability.ArcUpdate, err)
	return err
}

func (a *ArcTable) Snapshot(ctx context.Context, namespace string, root cid.Cid) (arcset.ArcSet, error) {
	value, err := a.next.Snapshot(ctx, namespace, root)
	a.recorder.ObserveArcTable(observability.ArcSnapshot, err)
	return value, err
}

func (a *ArcTable) SnapshotWithWorkBudget(ctx context.Context, namespace string, root cid.Cid, budget arctable.WorkBudget) (arcset.ArcSet, error) {
	value, err := a.next.SnapshotWithWorkBudget(ctx, namespace, root, budget)
	a.recorder.ObserveArcTable(observability.ArcSnapshot, err)
	return value, err
}

func (a *ArcTable) CreateSnapshot(ctx context.Context, namespace string, root cid.Cid, set arcset.ArcSet) error {
	snapshots, ok := a.next.(arctable.SnapshotArcTable)
	if !ok {
		return fmt.Errorf("ArcTable does not support snapshots")
	}
	err := snapshots.CreateSnapshot(ctx, namespace, root, set)
	a.recorder.ObserveArcTable(observability.ArcUpdate, err)
	return err
}

func (a *ArcTable) DeleteSnapshot(ctx context.Context, namespace string, root cid.Cid) error {
	next, ok := a.next.(arctable.SnapshotArcTable)
	if !ok {
		return fmt.Errorf("ArcTable does not support snapshots")
	}
	err := next.DeleteSnapshot(ctx, namespace, root)
	a.recorder.ObserveArcTable(observability.ArcUpdate, err)
	return err
}

func (a *ArcTable) MaterializedHeadState(ctx context.Context, namespace, name string) (arctable.HeadState, error) {
	next, ok := a.next.(arctable.HeadArcTable)
	if !ok {
		return arctable.HeadState{}, fmt.Errorf("ArcTable does not support materialized heads")
	}
	return next.MaterializedHeadState(ctx, namespace, name)
}

func (a *ArcTable) SetMaterializedHead(ctx context.Context, namespace, name string, revision uint64, root cid.Cid, sets []arctable.RootArcSet) error {
	next, ok := a.next.(arctable.HeadArcTable)
	if !ok {
		return fmt.Errorf("ArcTable does not support materialized heads")
	}
	err := next.SetMaterializedHead(ctx, namespace, name, revision, root, sets)
	a.recorder.ObserveArcTable(observability.ArcUpdate, err)
	return err
}

func (a *ArcTable) DeleteMaterializedHead(ctx context.Context, namespace, name string, revision uint64) error {
	next, ok := a.next.(arctable.HeadArcTable)
	if !ok {
		return fmt.Errorf("ArcTable does not support materialized heads")
	}
	err := next.DeleteMaterializedHead(ctx, namespace, name, revision)
	a.recorder.ObserveArcTable(observability.ArcUpdate, err)
	return err
}

func (a *ArcTable) GetParent(ctx context.Context, namespace string, root cid.Cid) (cid.Cid, error) {
	lineage, ok := a.next.(arctable.LineageReader)
	if !ok {
		return cid.Undef, fmt.Errorf("ArcTable does not expose version lineage")
	}
	return lineage.GetParent(ctx, namespace, root)
}

func (a *ArcTable) HasMaterializedRoot(ctx context.Context, namespace string, root cid.Cid) (bool, error) {
	index, ok := a.next.(arctable.MaterializedRootIndex)
	if !ok {
		return false, fmt.Errorf("ArcTable does not expose a materialized-root index")
	}
	return index.HasMaterializedRoot(ctx, namespace, root)
}

func (a *ArcTable) Iterate(ctx context.Context, namespace string, root cid.Cid) arcset.Iterator {
	a.recorder.ObserveArcTable(observability.ArcIterate, nil)
	return &observedIterator{next: a.next.Iterate(ctx, namespace, root), recorder: a.recorder}
}

type observedIterator struct {
	next     arcset.Iterator
	recorder *observability.Recorder
	once     sync.Once
}

func (i *observedIterator) Next() (arcset.Path, cid.Cid, bool) { return i.next.Next() }

func (i *observedIterator) Err() error {
	err := i.next.Err()
	i.observeError(err)
	return err
}

func (i *observedIterator) Close() {
	err := i.next.Err()
	i.next.Close()
	i.observeError(err)
}

func (i *observedIterator) observeError(err error) {
	if err != nil {
		i.once.Do(func() { i.recorder.ObserveArcTableError(err) })
	}
}

func (a *ArcTable) Close() error { return a.next.Close() }

func (a *ArcTable) SupportsConcurrentBranches() bool {
	branching, ok := a.next.(arctable.BranchingArcTable)
	return ok && branching.SupportsConcurrentBranches()
}

func (a *ArcTable) CreateNamespace(ctx context.Context, namespace string, cfg *bloom.NamespaceConfig) error {
	creator, ok := a.next.(arctable.NamespaceCreator)
	if !ok {
		return fmt.Errorf("ArcTable does not support namespace creation")
	}
	return creator.CreateNamespace(ctx, namespace, cfg)
}

var _ arctable.ArcTable = (*ArcTable)(nil)
var _ arctable.SnapshotArcTable = (*ArcTable)(nil)
var _ arctable.MaterializedRootIndex = (*ArcTable)(nil)
