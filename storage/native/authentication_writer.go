package embedded

import (
	"bytes"
	"context"
	"fmt"
	"time"

	gatewayobservation "github.com/dewebprotocol/malt-client/node/observability"

	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/nodeapi"

	"github.com/dewebprotocol/malt-core/auth/arcset"
	"github.com/dewebprotocol/malt-core/auth/coordinate"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

var (
	_ nodeapi.AuthenticationBuilder  = (*Service)(nil)
	_ nodeapi.AuthenticationUpdater  = (*Service)(nil)
	_ nodeapi.AuthenticationSnapshot = (*Service)(nil)
)

// WithRetainedWriterCacheBytes bounds original-relation and derived-vector
// snapshots together, separately from proof/preparation caches. Zero disables it.
// Without this option, writers share WithAuthenticationCacheBytes' total budget.
// An explicit shared AuthenticationCache already owns all layer budgets; this
// option cannot be combined with WithAuthenticationCache.
func WithRetainedWriterCacheBytes(n uint64) Option {
	return func(o *options) { o.writerCacheBytes = &n }
}

func WithAuthenticationRecoveryWork(n uint64) Option {
	return func(o *options) { o.recoveryWork = n }
}

func (s *Service) authenticationRecoveryWork() uint64 {
	if s.recoveryWork == 0 {
		return maxAuthenticationRecoveryWork
	}
	return s.recoveryWork
}

func (s *Service) RetainedWriterCacheStats() CacheLayerStats {
	if s.authenticationCache == nil {
		return CacheLayerStats{}
	}
	return s.authenticationCache.writers.stats()
}

func (s *Service) AuthenticationCacheStats() AuthenticationCacheStats {
	return s.authenticationCache.Stats()
}

// ResetRetainedWriterCache drops only reconstructible state. Callers establish
// quiescence when they need a strictly cold boundary.
func (s *Service) ResetRetainedWriterCache() {
	if s.authenticationCache != nil {
		s.authenticationCache.writers.clear()
	}
}

func (s *Service) cachedWriter(root cid.Cid) *authentication.Writer {
	if s.authenticationCache != nil {
		if value, ok := s.authenticationCache.writers.get(s.authenticationWriterKey(root)); ok {
			return value.(*authentication.Writer)
		}
	}
	return nil
}

func (s *Service) retainWriter(w *authentication.Writer) {
	if s.authenticationCache != nil {
		s.authenticationCache.writers.put(s.authenticationWriterKey(w.Root()), w, w.StateCharge())
	}
}

func (s *Service) authenticationWriter(ctx context.Context, root cid.Cid) (*authentication.Writer, error) {
	return s.authenticationWriterWithBudget(ctx, root, nil)
}

func (s *Service) authenticationWriterWithBudget(ctx context.Context, root cid.Cid, budget arctable.WorkBudget) (*authentication.Writer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if budget == nil {
		budget = newMaterializationTraversalBudget(s.authenticationRecoveryWork())
	}
	if err := budget.Spend(1); err != nil {
		return nil, err
	}
	if s.arcTableMode == "overwrite" {
		// Only the current relation version exists in this mode. An immutable
		// Writer can outlive it in memory, but cannot authorize an obsolete base.
		if _, err := s.table.Get(ctx, s.typedNamespace(), root, arcset.Path(typedMetadata)); err != nil {
			return nil, err
		}
	}
	if w := s.cachedWriter(root); w != nil {
		recordAuthenticationPhase(ctx, gatewayobservation.PhaseAuthenticationNodeHit, time.Now(), 1)
		return w, nil
	}
	started := time.Now()
	rows, err := s.typedSnapshot(ctx, root, budget)
	if err != nil {
		return nil, err
	}
	state, err := decodeTypedState(root, rows)
	if err != nil {
		return nil, err
	}
	recordAuthenticationPhase(ctx, gatewayobservation.PhaseAuthenticationRecovery, started, uint64(len(state.Entries)))
	if err := budget.Spend(uint64(len(state.Entries))); err != nil {
		return nil, err
	}
	started = time.Now()
	w, err := authentication.BuildWriter(ctx, s.engine, state)
	recordAuthenticationPhase(ctx, gatewayobservation.PhaseAuthenticationRebuild, started, uint64(len(state.Entries)))
	if err != nil {
		return nil, err
	}
	started = time.Now()
	if !w.Root().Equals(root) {
		return nil, fmt.Errorf("retained relation state does not match selected Root %s", root)
	}
	recordAuthenticationPhase(ctx, gatewayobservation.PhaseAuthenticationRootCheck, started, 1)
	s.retainWriter(w)
	return w, nil
}

// buildRetainedAuthentication performs local node computation and one atomic
// ArcTable commit. No complete vector export is needed for RebuildAuth.
func (s *Service) buildRetainedAuthentication(ctx context.Context, state engine.State) (cid.Cid, error) {
	s.authenticationMu.Lock()
	defer s.authenticationMu.Unlock()
	release, err := s.acquireWritable(ctx)
	if err != nil {
		return cid.Undef, err
	}
	defer release()
	w, err := authentication.BuildWriter(ctx, s.engine, state)
	if err != nil {
		return cid.Undef, err
	}
	rows, err := encodeTypedState(state)
	if err != nil {
		return cid.Undef, err
	}
	target, stage, err := s.authenticationWriteTarget(ctx)
	if err != nil {
		return cid.Undef, err
	}
	if err := target.table.Update(ctx, s.typedNamespace(), w.Root(), cid.Undef, rows); err != nil {
		return cid.Undef, err
	}
	if stage != nil {
		if err := stage.commitRoot(ctx, w.Root().String()); err != nil {
			return cid.Undef, err
		}
	}
	s.retainWriter(w)
	return w.Root(), nil
}

// Meter only the staged immutable record. Materialized Head views have a
// separate lifetime and are never part of the lineage reservation.
func (s *Service) authenticationWriteTarget(ctx context.Context) (*Service, *materializationStagingKV, error) {
	if backend.RecordReservationFrom(ctx) == nil {
		return s, nil, nil
	}
	return s.stagedMaterializer()
}

// ApplyAuthentication computes an immutable child of a selected Root using
// Core's retained Writer. Before targets, count and payload semantics are checked
// by Core. RebuildAuth stores original changed labels, deletion tombstones and
// the parent link, never derived vectors. A result is an operational root, not
// a portable transition proof, publication or trusted-root acceptance.
func (s *Service) ApplyAuthentication(ctx context.Context, previous cid.Cid, delta authentication.Delta) (cid.Cid, error) {
	s.authenticationMu.Lock()
	defer s.authenticationMu.Unlock()
	release, err := s.acquireWritable(ctx)
	if err != nil {
		return cid.Undef, err
	}
	defer release()
	base, err := s.authenticationWriter(ctx, previous)
	if err != nil {
		return cid.Undef, err
	}
	next, err := base.Apply(ctx, delta)
	if err != nil {
		return cid.Undef, err
	}
	if next.Root().Equals(previous) {
		return previous, nil
	}
	target, stage, err := s.authenticationWriteTarget(ctx)
	if err != nil {
		return cid.Undef, err
	}
	if s.authenticationStorage != RebuildAuth {
		candidate, err := next.Export(ctx)
		if err != nil {
			return cid.Undef, err
		}
		if _, err := target.materializeAuthentication(ctx, candidate); err != nil {
			return cid.Undef, err
		}
	} else {
		rows := make(map[arcset.Path]cid.Cid, len(delta.Changes)+1)
		relations := base.Len()
		for _, change := range delta.Changes {
			if !change.Before.Equals(change.After) {
				rows[typedLabelPath(change.Label)] = change.After
				if !change.Before.Defined() {
					relations++
				} else if !change.After.Defined() {
					relations--
				}
			}
		}
		if delta.Count != nil && relations > next.Len() {
			if err := truncateListRows(ctx, base, *delta.Count, relations-next.Len(), rows); err != nil {
				return cid.Undef, err
			}
		}
		if delta.PayloadCID != nil {
			meta, err := encodeTypedState(engine.State{PayloadCID: *delta.PayloadCID})
			if err != nil {
				return cid.Undef, err
			}
			values, err := arcset.ToPathMap(meta)
			if err != nil {
				return cid.Undef, err
			}
			rows[arcset.Path(typedMetadata)] = values[arcset.Path(typedMetadata)]
		}
		arcs, err := arcset.NewArcSetFromPaths(rows)
		if err != nil {
			return cid.Undef, err
		}
		if err := target.table.Update(ctx, s.typedNamespace(), next.Root(), previous, arcs); err != nil {
			return cid.Undef, err
		}
	}
	if stage != nil {
		if err := stage.commitRoot(ctx, next.Root().String()); err != nil {
			return cid.Undef, err
		}
	}
	// Failed commits cannot seed a later read or writer cache hit.
	s.retainWriter(next)
	return next.Root(), nil
}

// After Core accepts the delta, the difference in relation counts tells us
// exactly how many further bindings the suffix cut removed. Probe consecutive
// indices for a dense tail. At the first hole, enumerate actual labels once.
func truncateListRows(ctx context.Context, base *authentication.Writer, cutoff, removed uint64, rows map[arcset.Path]cid.Cid) error {
	for offset := uint64(0); offset < removed; offset++ {
		label := coordinate.EncodeIndex(cutoff + offset)
		target, err := base.Lookup(ctx, label)
		if err != nil {
			return err
		}
		if !target.Defined() {
			state, err := base.State(ctx)
			if err != nil {
				return err
			}
			for _, entry := range state.Entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				// Core List labels are fixed-width unsigned big-endian indices.
				if bytes.Compare(entry.Label, label) >= 0 {
					rows[typedLabelPath(entry.Label)] = cid.Undef
				}
			}
			return nil
		}
		rows[typedLabelPath(label)] = cid.Undef
	}
	return nil
}

func (s *Service) authenticationWriterKey(root cid.Cid) string {
	return s.authenticationCacheKey(root) + "/" + s.authenticationBackendContext()
}
