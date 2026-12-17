package embedded

import (
	"context"
	"encoding/base64"
	"fmt"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/observed"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	"github.com/dewebprotocol/malt-core/auth/coordinate"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/traversal"
	cid "github.com/ipfs/go-cid"
)

func typedLabelPath(label []byte) arcset.Path {
	return arcset.Path(typedStatePrefix + "label/" + base64.RawURLEncoding.EncodeToString(label))
}

type selectedRelation struct {
	root, target cid.Cid
	label        []byte
}

// lookupRelation uses original labels, never authentication coordinates or
// tree traversal. A missing input view is an error, not a negative binding.
func (s *Service) lookupRelation(ctx context.Context, root cid.Cid, label []byte) (selectedRelation, error) {
	if _, err := s.table.Get(ctx, s.typedNamespace(), root, arcset.Path(typedMetadata)); err != nil {
		if arctable.IsNotFound(err) {
			return selectedRelation{}, s.rootNotMaterialized(root, err)
		}
		return selectedRelation{}, err
	}
	target, err := s.table.Get(ctx, s.typedNamespace(), root, typedLabelPath(label))
	if arctable.IsNotFound(err) {
		target, err = cid.Undef, nil
	}
	return selectedRelation{root: root, target: target, label: label}, err
}

// authenticateRelations resolves the complete requested path first. Core then
// proves the selected relations concurrently at their exact Roots, preserving
// path order in the response. Disagreement with ArcTable fails closed. Core
// still owns proof semantics and client verification.
func (s *Service) authenticateRelations(ctx context.Context, e *engine.Engine, q protocol.AuthenticationRequest, budget *materializationTraversalBudget) (protocol.AuthenticationResult, error) {
	lookupCtx := observed.ForRelations(kvstore.WithReadWorkBudget(ctx, budget))
	current := cid.MustParse(q.Root)
	if err := e.CheckRoot(current); err != nil {
		return protocol.AuthenticationResult{}, err
	}
	relations := make([]selectedRelation, 0, len(q.Steps))
	for i, label := range q.Steps {
		if err := e.CheckRoot(current); err != nil {
			return protocol.AuthenticationResult{}, err
		}
		relation, err := s.lookupRelation(lookupCtx, current, label)
		if err != nil {
			return protocol.AuthenticationResult{}, fmt.Errorf("step %d relation: %w", i, err)
		}
		relations = append(relations, relation)
		current = relation.target
		if !current.Defined() {
			break
		}
	}
	prove := func(ctx context.Context, relation selectedRelation) (engine.Result, error) {
		nodes, err := s.authenticationNodes(ctx, relation.root, budget)
		if err != nil {
			return engine.Result{}, err
		}
		proof, err := e.Prove(ctx, relation.root, relation.label, observability.ObserveNodes(ctx, nodes))
		if err != nil {
			return engine.Result{}, err
		}
		if proof.Present != relation.target.Defined() || (proof.Present && !proof.Target.Equals(relation.target)) {
			return engine.Result{}, authenticationMalformed("retained relation disagrees with selected Root")
		}
		return proof, nil
	}
	result := protocol.AuthenticationResult{Profile: q.Profile, Traversal: traversal.Traversal{Results: make([]engine.Result, len(relations))}}
	jobs := make([]func(context.Context) error, 0, len(relations)+1)
	for i, relation := range relations {
		jobs = append(jobs, func(ctx context.Context) error {
			proof, err := prove(ctx, relation)
			if err != nil {
				return fmt.Errorf("step %d proof: %w", i, err)
			}
			result.Traversal.Results[i] = proof
			return nil
		})
	}
	if !current.Defined() {
		index := uint64(len(relations) - 1)
		result.AbsentStep = &index
	} else {
		result.Resolved = current.String()
		switch q.Operation {
		case "binding":
			relation, err := s.lookupRelation(lookupCtx, current, *q.Label)
			if err != nil {
				return protocol.AuthenticationResult{}, err
			}
			jobs = append(jobs, func(ctx context.Context) error {
				proof, err := prove(ctx, relation)
				if err != nil {
					return err
				}
				result.Binding = &proof
				return nil
			})
		case "range":
			jobs = append(jobs, func(ctx context.Context) error {
				nodes, err := s.authenticationNodes(ctx, current, budget)
				if err != nil {
					return err
				}
				proof, err := e.ProveRange(ctx, current, *q.Start, q.End, observability.ObserveNodes(ctx, nodes))
				if err != nil {
					return err
				}
				// Core determines authenticated sequence geometry. Bind each
				// segment to the retained label without redefining range semantics.
				lookupCtx := observed.ForRelations(kvstore.WithReadWorkBudget(ctx, budget))
				for offset, segment := range proof.Segments {
					label := coordinate.EncodeIndex(*q.Start + uint64(offset))
					target, err := s.table.Get(lookupCtx, s.typedNamespace(), current, typedLabelPath(label))
					if err != nil {
						return err
					}
					if !target.Equals(segment.Target) {
						return authenticationMalformed("retained range relation disagrees with selected Root")
					}
				}
				result.Range = &proof
				return nil
			})
		}
	}
	if err := runAuthenticationProofs(ctx, jobs, s.proofExecutor); err != nil {
		return protocol.AuthenticationResult{}, err
	}
	return result, nil
}
