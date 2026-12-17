package embedded

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	"github.com/dewebprotocol/malt-core/auth/arcset/materializer"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

// These are Gateway ArcTable row encodings, never application labels or
// authentication coordinates. Original label bytes remain recoverable.
const typedStatePrefix = "gateway/auth-state/2/"
const typedMetadata = typedStatePrefix + "metadata"

func (s *Service) typedNamespace() string {
	return typedNamespace(s.scope)
}

func typedNamespace(scope string) string {
	return "gateway/auth-labels/2/" + base64.RawURLEncoding.EncodeToString([]byte(scope))
}

type authenticationNodeAccess struct {
	materializer.NodeLookup
	materializer.NodeUpdater
}

func (s *Service) authNodes() authenticationNodeAccess {
	nodes := durableAuthenticationNodes{table: s.table, scope: s.scope}
	var lookup materializer.NodeLookup = nodes
	if s.materializationCache != nil {
		lookup = s.materializationCache.Wrap(s.scope, nodes)
	}
	return authenticationNodeAccess{NodeLookup: lookup, NodeUpdater: nodes}
}
func (s *Service) Authenticate(ctx context.Context, q protocol.AuthenticationRequest) (result protocol.AuthenticationResult, err error) {
	ctx = serializeAuthenticationObservations(ctx)
	started := time.Now()
	proofBytes := 0
	defer func() {
		if q.Operation == "resolve" {
			s.metrics.ObserveResolve(time.Since(started), proofBytes, err)
		} else {
			s.metrics.ObserveRead(time.Since(started), proofBytes, err)
		}
	}()
	release, err := s.acquireReadable(ctx)
	if err != nil {
		return protocol.AuthenticationResult{}, err
	}
	defer release()
	if err := q.Validate(); err != nil {
		return protocol.AuthenticationResult{}, &backend.ServiceError{Code: backend.ErrorInvalidArgument, Message: err.Error()}
	}
	if err := ctx.Err(); err != nil {
		return protocol.AuthenticationResult{}, err
	}
	key, err := s.authenticationQueryKey(q)
	if err != nil {
		return protocol.AuthenticationResult{}, err
	}
	if cached, ok := s.authenticationCache.query.get(key); ok {
		wire := cached.([]byte)
		result, err := protocol.DecodeProofList(q, wire)
		if err != nil {
			return result, err
		}
		proofBytes = len(wire)
		recordAuthenticationPhase(ctx, observability.PhaseAuthenticationQueryHit, time.Now(), 1)
		return result, nil
	}
	e, err := s.authenticationEngine(ctx)
	if err != nil {
		return protocol.AuthenticationResult{}, err
	}
	budget := newMaterializationTraversalBudget(s.authenticationRecoveryWork())
	result, err = s.authenticateRelations(ctx, e, q, budget)
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return protocol.AuthenticationResult{}, err
	}
	// The in-process capability can return a valid typed result larger than
	// the binary media limit. Cache only representable evidence.
	if wire, encodeErr := protocol.EncodeProofList(q, result); encodeErr == nil {
		proofBytes = len(wire)
		s.authenticationCache.query.put(key, wire, uint64(proofBytes))
	}
	return result, nil
}
func (s *Service) AuthenticationCandidate(ctx context.Context, root cid.Cid) (protocol.AuthenticationCandidate, error) {
	release, err := s.acquireReadable(ctx)
	if err != nil {
		return protocol.AuthenticationCandidate{}, err
	}
	defer release()
	state, err := s.retainedAuthenticationState(ctx, root)
	if err != nil {
		return protocol.AuthenticationCandidate{}, err
	}
	nodes, err := s.authenticationNodes(ctx, root, nil)
	if err != nil {
		return protocol.AuthenticationCandidate{}, err
	}
	return authentication.Export(ctx, s.engine, root, state, nodes)
}

func (s *Service) MaterializeAuthentication(ctx context.Context, candidate protocol.AuthenticationCandidate) (root string, err error) {
	started := time.Now()
	defer func() { s.metrics.ObserveStructure(time.Since(started), err) }()
	// Serialize writers before taking the scope lease to preserve lock ordering.
	s.authenticationMu.Lock()
	defer s.authenticationMu.Unlock()
	release, err := s.acquireWritable(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	if backend.RecordReservationFrom(ctx) != nil {
		staged, stage, stageErr := s.stagedMaterializer()
		if stageErr != nil {
			return "", stageErr
		}
		root, err = staged.materializeAuthentication(ctx, candidate)
		if err == nil {
			err = stage.commitRoot(ctx, root)
		}
	} else {
		root, err = s.materializeAuthentication(ctx, candidate)
	}
	if err == nil {
		s.retainInstalledAuthentication(candidate)
	}
	return root, err
}

// materializeAuthentication runs under the caller's writer lock and scope
// lease. A batch uses the same implementation against its private KV overlay.
func (s *Service) materializeAuthentication(ctx context.Context, candidate protocol.AuthenticationCandidate) (string, error) {
	root, err := cid.Decode(candidate.Root)
	if err != nil {
		return "", err
	}
	arcs, err := encodeTypedState(candidate.State)
	if err != nil {
		return "", err
	}
	desired := arcs
	existing, lookupErr := s.typedSnapshot(ctx, root, nil)
	if lookupErr == nil {
		before, err := arcset.ToPathMap(existing)
		if err != nil {
			return "", err
		}
		after, err := arcset.ToPathMap(arcs)
		if err != nil {
			return "", err
		}
		if len(before) != len(after) {
			return "", fmt.Errorf("Root already retains a different input view")
		}
		for key, value := range after {
			old, ok := before[key]
			if !ok || !old.Equals(value) {
				return "", fmt.Errorf("Root already retains a different input view")
			}
		}
		if err := s.materializeAuthenticationNodes(ctx, candidate); err != nil {
			return "", err
		}
		return root.String(), nil
	}
	if !errors.Is(lookupErr, errNoTypedState) {
		return "", lookupErr
	}
	previous := cid.Undef
	if candidate.Previous != "" {
		previous, err = cid.Decode(candidate.Previous)
		if err != nil {
			return "", err
		}
		if _, _, err := maltcid.ParseRoot(previous); err != nil {
			return "", err
		}
		lineageBudget := newMaterializationTraversalBudget(maxAuthenticationRecoveryWork)
		old, err := s.typedSnapshot(ctx, previous, lineageBudget)
		if err != nil {
			return "", err
		}
		if _, err := decodeTypedState(previous, old); err != nil {
			return "", err
		}
		before, err := arcset.ToPathMap(old)
		if err != nil {
			return "", err
		}
		after, err := arcset.ToPathMap(arcs)
		if err != nil {
			return "", err
		}
		delta := make(map[arcset.Path]cid.Cid)
		for key, value := range after {
			if old, ok := before[key]; !ok || !old.Equals(value) {
				delta[key] = value
			}
		}
		for key := range before {
			if _, ok := after[key]; !ok {
				delta[key] = cid.Undef
			}
		}
		arcs, err = arcset.NewArcSetFromPaths(delta)
		if err != nil {
			return "", err
		}
	}
	if s.arcTableMode == "overwrite" {
		// A candidate is a complete view even when it has no lineage base.
		// Overwrite.Update applies a delta, so delete every stale current row.
		current, err := s.table.Snapshot(ctx, s.typedNamespace(), cid.Undef)
		if err != nil {
			return "", err
		}
		before, err := arcset.ToPathMap(current)
		if err != nil {
			return "", err
		}
		after, err := arcset.ToPathMap(desired)
		if err != nil {
			return "", err
		}
		for key := range before {
			if _, keep := after[key]; !keep {
				after[key] = cid.Undef
			}
		}
		arcs, err = arcset.NewArcSetFromPaths(after)
		if err != nil {
			return "", err
		}
	}
	// Materialization verifies at the exact client Root before writing nodes.
	// The ArcTable version becomes visible only after those writes succeed.
	if err := s.materializeAuthenticationNodes(ctx, candidate); err != nil {
		return "", err
	}
	if err := s.table.Update(ctx, s.typedNamespace(), root, previous, arcs); err != nil {
		return "", err
	}
	return root.String(), nil
}

func encodeTypedState(state engine.State) (arcset.ArcSet, error) {
	meta := state.PayloadCID.Bytes()
	digest, err := mh.Encode(meta, mh.IDENTITY)
	if err != nil {
		return nil, err
	}
	rows := map[arcset.Path]cid.Cid{arcset.Path(typedMetadata): cid.NewCidV1(cid.Raw, digest)}
	for _, entry := range state.Entries {
		if len(entry.Label) == 0 {
			return nil, &backend.ServiceError{Code: backend.ErrorInvalidArgument, Message: "retained label must be nonempty"}
		}
		key := typedLabelPath(entry.Label)
		if _, exists := rows[key]; exists {
			return nil, errors.New("duplicate retained label")
		}
		rows[key] = entry.Target
	}
	return arcset.NewArcSetFromPaths(rows)
}
func decodeTypedState(root cid.Cid, arcs arcset.ArcSet) (engine.State, error) {
	d, _, err := maltcid.ParseRoot(root)
	if err != nil {
		return engine.State{}, err
	}
	state := engine.State{Descriptor: d, Entries: []engine.Entry{}}
	rows, err := arcset.ToPathMap(arcs)
	if err != nil {
		return state, err
	}
	meta, ok := rows[arcset.Path(typedMetadata)]
	if !ok {
		return state, errors.New("root has no retained typed input view")
	}
	decoded, err := mh.Decode(meta.Hash())
	if err != nil || meta.Prefix().Codec != cid.Raw || decoded.Code != mh.IDENTITY {
		return state, errors.New("invalid typed state metadata")
	}
	if len(decoded.Digest) > 0 {
		state.PayloadCID, err = cid.Cast(decoded.Digest)
		if err != nil {
			return state, fmt.Errorf("invalid retained payload CID: %w", err)
		}
	}
	for key, target := range rows {
		if key == arcset.Path(typedMetadata) {
			continue
		}
		path := key.String()
		if !strings.HasPrefix(path, typedStatePrefix+"label/") {
			return state, fmt.Errorf("unexpected typed state row %q", path)
		}
		data, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(path, typedStatePrefix+"label/"))
		if err != nil {
			return state, err
		}
		if len(data) == 0 || base64.RawURLEncoding.EncodeToString(data) != strings.TrimPrefix(path, typedStatePrefix+"label/") {
			return state, errors.New("noncanonical label row")
		}
		value := append([]byte{}, data...)
		state.Entries = append(state.Entries, engine.Entry{Label: value, Target: target})
	}
	return state, nil
}

var errNoTypedState = errors.New("typed input view is not materialized")

func (s *Service) typedSnapshot(ctx context.Context, root cid.Cid, budget arctable.WorkBudget) (arcset.ArcSet, error) {
	if index, ok := s.table.(arctable.MaterializedRootIndex); ok {
		lookupCtx := ctx
		if budget != nil {
			lookupCtx = kvstore.WithReadWorkBudget(ctx, budget)
		}
		present, err := index.HasMaterializedRoot(lookupCtx, s.typedNamespace(), root)
		if err != nil {
			return nil, err
		}
		if !present {
			return nil, s.rootNotMaterialized(root, errNoTypedState)
		}
	}
	var arcs arcset.ArcSet
	var err error
	if budget == nil {
		arcs, err = s.table.Snapshot(ctx, s.typedNamespace(), root)
	} else {
		arcs, err = s.table.SnapshotWithWorkBudget(ctx, s.typedNamespace(), root, budget)
	}
	if arctable.IsNotFound(err) {
		return nil, s.rootNotMaterialized(root, errNoTypedState)
	}
	if err != nil {
		return nil, err
	}
	rows, err := arcset.ToPathMap(arcs)
	if err != nil {
		return nil, err
	}
	if _, exists := rows[arcset.Path(typedMetadata)]; !exists {
		return nil, s.rootNotMaterialized(root, errNoTypedState)
	}
	return arcs, nil
}
func (s *Service) retainedAuthenticationState(ctx context.Context, root cid.Cid) (engine.State, error) {
	if _, _, err := maltcid.ParseRoot(root); err != nil {
		return engine.State{}, err
	}
	arcs, err := s.typedSnapshot(ctx, root, newMaterializationTraversalBudget(maxAuthenticationRecoveryWork))
	if err != nil {
		return engine.State{}, err
	}
	return decodeTypedState(root, arcs)
}

// typedTargets includes opaque metadata content as well as indexed bindings.
func typedTargets(state engine.State) []cid.Cid {
	targets := make([]cid.Cid, 0, len(state.Entries)+1)
	if state.PayloadCID.Defined() {
		targets = append(targets, state.PayloadCID)
	}
	for _, entry := range state.Entries {
		targets = append(targets, entry.Target)
	}
	return targets
}
