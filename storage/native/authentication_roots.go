package embedded

import (
	"context"
	"fmt"

	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	"github.com/dewebprotocol/malt-core/auth/arcset/materializer"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

// SnapshotAuthentication returns the complete retained input view after checking
// it against the selected Root. It does not establish client trust.
func (s *Service) SnapshotAuthentication(ctx context.Context, root cid.Cid) (engine.State, error) {
	release, err := s.acquireReadable(ctx)
	if err != nil {
		return engine.State{}, err
	}
	defer release()
	if s.authenticationStorage == RebuildAuth {
		w, err := s.authenticationWriter(ctx, root)
		if err != nil {
			return engine.State{}, err
		}
		return w.State(ctx)
	}
	budget := newMaterializationTraversalBudget(maxMaterializationTraversalWork)
	rows, err := s.typedSnapshot(ctx, root, budget)
	if err != nil {
		return engine.State{}, err
	}
	state, err := decodeTypedState(root, rows)
	if err != nil {
		return engine.State{}, err
	}
	nodes, err := s.authenticationNodesForState(ctx, root, state, budget)
	if err != nil {
		return engine.State{}, err
	}
	if err := s.engine.ValidateState(kvstore.WithReadWorkBudget(ctx, budget.authenticationReads()), root, state, nodes); err != nil {
		return engine.State{}, err
	}
	return state, nil
}

// BuildAuthentication materializes a Gateway merge result using its exact
// descriptor. It creates no publication or trusted-root decision.
func (s *Service) BuildAuthentication(ctx context.Context, state engine.State) (cid.Cid, error) {
	if s.authenticationStorage == RebuildAuth {
		return s.buildRetainedAuthentication(ctx, state)
	}
	candidate, err := authentication.Prepare(ctx, s.engine, state)
	if err != nil {
		return cid.Undef, err
	}
	root, err := s.MaterializeAuthentication(ctx, candidate)
	if err != nil {
		return cid.Undef, err
	}
	return cid.Decode(root)
}

// RequireMaterializedRoot is a bounded placement check. Full integrity is
// checked separately when publishing or snapshotting a reachable graph.
func (s *Service) RequireMaterializedRoot(ctx context.Context, root cid.Cid) error {
	if _, _, err := maltcid.ParseRoot(root); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	release, err := s.acquireReadable(ctx)
	if err != nil {
		return err
	}
	defer release()
	if index, ok := s.table.(arctable.MaterializedRootIndex); ok {
		present, err := index.HasMaterializedRoot(ctx, s.typedNamespace(), root)
		if err != nil {
			return err
		}
		if !present {
			return s.rootNotMaterialized(root, nil)
		}
		return nil
	}
	_, err = s.typedSnapshot(ctx, root, newMaterializationTraversalBudget(maxMaterializationTraversalWork))
	return err
}

func (s *Service) validateMaterializedRoot(ctx context.Context, root cid.Cid, budget *materializationTraversalBudget, visitTarget func(cid.Cid)) error {
	_, err := s.validatedMaterializedSnapshot(ctx, root, budget, visitTarget)
	return err
}

func (s *Service) validatedMaterializedSnapshot(ctx context.Context, root cid.Cid, budget *materializationTraversalBudget, visitTarget func(cid.Cid)) (arcset.ArcSet, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, _, err := maltcid.ParseRoot(root); err != nil {
		return nil, err
	}
	if err := budget.Spend(1); err != nil {
		return nil, err
	}
	snapshot, err := s.typedSnapshot(ctx, root, budget)
	if err != nil {
		return nil, err
	}
	state, err := decodeTypedState(root, snapshot)
	if err != nil {
		return nil, err
	}
	nodes, err := s.authenticationNodesForState(ctx, root, state, budget)
	if err != nil {
		return nil, err
	}
	if err := s.engine.ValidateState(kvstore.WithReadWorkBudget(ctx, budget.authenticationReads()), root, state, nodes); err != nil {
		return nil, err
	}
	if visitTarget != nil {
		for _, target := range typedTargets(state) {
			visitTarget(target)
		}
	}
	return snapshot, nil
}

// Recovery can consume the retained view already read for validation. Do not
// charge a second lineage scan on a cold publication or restart.
func (s *Service) authenticationNodesForState(ctx context.Context, root cid.Cid, state engine.State, budget arctable.WorkBudget) (materializer.NodeLookup, error) {
	if s.authenticationStorage != RebuildAuth {
		return s.authenticationNodes(ctx, root, budget)
	}
	if cached := s.authenticationCache.get(s.authenticationCacheKey(root)); cached != nil {
		return cached.nodes, nil
	}
	return s.rebuildAuthenticationState(ctx, root, state, budget)
}

// CreateReachableSnapshots explicitly retains complete views of the selected
// reachable graph. The caller chooses the Roots; no automatic snapshot policy
// is attached to installation, version count or publication.
func (s *Service) CreateReachableSnapshots(ctx context.Context, root cid.Cid) error {
	s.authenticationMu.Lock()
	defer s.authenticationMu.Unlock()
	release, err := s.acquireWritable(ctx)
	if err != nil {
		return err
	}
	defer release()
	snapshots, ok := s.table.(arctable.SnapshotArcTable)
	if !ok {
		return fmt.Errorf("ArcTable does not support snapshots")
	}
	views, err := s.reachableViews(ctx, root)
	if err != nil {
		return err
	}
	for _, view := range views {
		if err := snapshots.CreateSnapshot(ctx, s.typedNamespace(), view.Root, view.Arcs); err != nil {
			return err
		}
	}
	return nil
}

// CreateSnapshot explicitly pins one Root, without recursively pinning targets.
func (s *Service) CreateSnapshot(ctx context.Context, root cid.Cid) error {
	s.authenticationMu.Lock()
	defer s.authenticationMu.Unlock()
	release, err := s.acquireWritable(ctx)
	if err != nil {
		return err
	}
	defer release()
	snapshots, ok := s.table.(arctable.SnapshotArcTable)
	if !ok {
		return fmt.Errorf("ArcTable does not support snapshots")
	}
	arcs, err := s.validatedMaterializedSnapshot(ctx, root, newMaterializationTraversalBudget(maxMaterializationTraversalWork), nil)
	if err != nil {
		return err
	}
	return snapshots.CreateSnapshot(ctx, s.typedNamespace(), root, arcs)
}

func (s *Service) DeleteSnapshot(ctx context.Context, root cid.Cid) error {
	release, err := s.acquireWritable(ctx)
	if err != nil {
		return err
	}
	defer release()
	snapshots, ok := s.table.(arctable.SnapshotArcTable)
	if !ok {
		return fmt.Errorf("ArcTable does not support snapshots")
	}
	return snapshots.DeleteSnapshot(ctx, s.typedNamespace(), root)
}

// PreparePublication validates the reachable graph. It does not retain snapshots
// or advance any materialized head, published ref or client trust decision.
func (s *Service) PreparePublication(ctx context.Context, root cid.Cid) error {
	release, err := s.acquireReadable(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, err = s.reachableViews(ctx, root)
	return err
}

// MaterializeHead replaces the complete views owned by one application head.
// Revision ordering prevents delayed publication work from rolling it back.
func (s *Service) MaterializeHead(ctx context.Context, name string, revision uint64, root cid.Cid) error {
	if name == "" || revision == 0 || !root.Defined() {
		return fmt.Errorf("head name, positive revision and Root are required")
	}
	s.authenticationMu.Lock()
	defer s.authenticationMu.Unlock()
	release, err := s.acquireWritable(ctx)
	if err != nil {
		return err
	}
	defer release()
	heads, ok := s.table.(arctable.HeadArcTable)
	if !ok {
		return fmt.Errorf("ArcTable does not support materialized heads")
	}
	state, err := heads.MaterializedHeadState(ctx, s.typedNamespace(), name)
	if err != nil {
		return err
	}
	if state.Revision > revision {
		return nil
	}
	if state.Revision == revision {
		if !state.Root.Equals(root) {
			return fmt.Errorf("materialized head revision identifies a different Root")
		}
		return nil
	}
	views, err := s.reachableViewsWithBudget(ctx, root, newMaterializationTraversalBudget(s.headTraversalWork))
	if err != nil {
		return err
	}
	return heads.SetMaterializedHead(ctx, s.typedNamespace(), name, revision, root, views)
}

func (s *Service) ReleaseHead(ctx context.Context, name string, revision uint64) error {
	release, err := s.acquireWritable(ctx)
	if err != nil {
		return err
	}
	defer release()
	heads, ok := s.table.(arctable.HeadArcTable)
	if !ok {
		return fmt.Errorf("ArcTable does not support materialized heads")
	}
	return heads.DeleteMaterializedHead(ctx, s.typedNamespace(), name, revision)
}

func (s *Service) reachableViews(ctx context.Context, root cid.Cid) ([]arctable.RootArcSet, error) {
	return s.reachableViewsWithBudget(ctx, root, newMaterializationTraversalBudget(maxMaterializationTraversalWork))
}

func (s *Service) reachableViewsWithBudget(ctx context.Context, root cid.Cid, budget *materializationTraversalBudget) ([]arctable.RootArcSet, error) {
	if _, _, err := maltcid.ParseRoot(root); err != nil {
		return nil, err
	}
	queue := []cid.Cid{root}
	seen := map[string]bool{root.KeyString(): true}
	var views []arctable.RootArcSet
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		arcs, err := s.validatedMaterializedSnapshot(ctx, current, budget, func(target cid.Cid) {
			if maltcid.IsMaltCid(target) && !seen[target.KeyString()] {
				seen[target.KeyString()] = true
				queue = append(queue, target)
			}
		})
		if err != nil {
			return nil, err
		}
		views = append(views, arctable.RootArcSet{Root: current, Arcs: arcs})
	}
	return views, nil
}

func authenticationMalformed(message string) error {
	return &backend.ServiceError{Code: backend.ErrorMalformedData, Message: message}
}
func authenticationConflict(message string) error {
	return &backend.ServiceError{Code: backend.ErrorConflict, Message: message}
}
func authenticationUnavailable(message string) error {
	return &backend.ServiceError{Code: backend.ErrorUnavailable, Message: message}
}
