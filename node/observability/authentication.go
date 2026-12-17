package observability

import (
	"context"

	"github.com/dewebprotocol/malt-core/auth/arcset/materializer"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
)

// ObserveNodes records injected node lookup without timing inside Core.
func ObserveNodes(ctx context.Context, nodes materializer.NodeLookup) materializer.NodeLookup {
	if !Enabled(ctx) {
		return nodes
	}
	return &observedNodes{NodeLookup: nodes}
}

type observedNodes struct{ materializer.NodeLookup }

func (n *observedNodes) GetNode(ctx context.Context, ref maltcid.NodeRef) ([]commitment.Cell, error) {
	finish := Start(ctx, PhaseMaterialization)
	cells, err := n.NodeLookup.GetNode(ctx, ref)
	var size uint64
	for _, cell := range cells {
		size += uint64(len(cell))
	}
	finish(1, uint64(len(cells)), size)
	return cells, err
}

// ObserveBackend preserves the backend's prepared-opening capability. Each
// request owns its context; shared backends and witnesses retain no observers.
func ObserveBackend(ctx context.Context, backend commitment.Backend, profile maltcid.ProfileID) engine.Profile {
	b := &observedBackend{Backend: backend, profile: profile, ctx: ctx}
	if prepared, ok := backend.(commitment.PreparedProver); ok {
		return &observedPreparedBackend{observedBackend: b, prepared: prepared}
	}
	return b
}

type observedBackend struct {
	commitment.Backend
	profile maltcid.ProfileID
	ctx     context.Context
}

func (b *observedBackend) ProfileID() maltcid.ProfileID { return b.profile }
func (b *observedBackend) Prove(root commitment.Value, cells []commitment.Cell, index uint64) (commitment.Cell, []byte, error) {
	if b.ctx == nil {
		return b.Backend.Prove(root, cells, index)
	}
	finish := Start(b.ctx, PhaseOpeningGeneration)
	cell, proof, err := b.Backend.Prove(root, cells, index)
	finish(1, 1, uint64(len(proof)))
	return cell, proof, err
}
func (b *observedBackend) VerifyIndex(root commitment.Value, index uint64, cell commitment.Cell, proof []byte) (bool, error) {
	if b.ctx == nil {
		return b.Backend.VerifyIndex(root, index, cell, proof)
	}
	finish := Start(b.ctx, PhaseOpeningVerification)
	valid, err := b.Backend.VerifyIndex(root, index, cell, proof)
	finish(1, 1, 0)
	return valid, err
}

type observedPreparedBackend struct {
	*observedBackend
	prepared commitment.PreparedProver
}

func (b *observedPreparedBackend) PrepareOpening(root commitment.Value, cells []commitment.Cell) (commitment.Opening, error) {
	finish := Start(b.ctx, PhaseOpeningPreparation)
	opening, err := b.prepared.PrepareOpening(root, cells)
	finish(0, 0, 0)
	if err != nil || opening == nil {
		return nil, err
	}
	return ObserveOpening(b.ctx, opening), nil
}

// ObserveOpening measures proof generation on an individual backend opening.
// Place it inside any result cache so hits do not count as generation.
func ObserveOpening(ctx context.Context, opening commitment.Opening) commitment.Opening {
	if !Enabled(ctx) {
		return opening
	}
	return &observedOpening{Opening: opening, ctx: ctx}
}

type observedOpening struct {
	commitment.Opening
	ctx context.Context
}

func (o *observedOpening) Open(index uint64) (commitment.Cell, []byte, error) {
	finish := Start(o.ctx, PhaseOpeningGeneration)
	cell, proof, err := o.Opening.Open(index)
	finish(1, 1, uint64(len(proof)))
	return cell, proof, err
}
