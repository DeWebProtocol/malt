package encrypted

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/dewebprotocol/malt-client/unixfs"
	"github.com/dewebprotocol/malt-client/writeplan"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/auth/commitment/ipa"
	"github.com/dewebprotocol/malt-core/auth/commitment/kzg"
	"github.com/dewebprotocol/malt-core/auth/coordinate"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

// SnapshotBlockStore is the owner-local CAS used while one encrypted snapshot
// is prepared. Nothing in this capability is a remote publication authority.
type SnapshotBlockStore interface {
	BlockWriter
	unixfs.BlockGetter
}

// SnapshotOptions separates owner-local computation from the untrusted remote
// publication capabilities. Publish replays only locally computed objects and
// rejects every substituted remote CID/root.
type SnapshotOptions struct {
	Backend            maltcid.BackendKind
	LocalBlocks        SnapshotBlockStore
	RemoteGraph        CandidatePublisher
	RemoteBlocks       BlockWriter
	PlaintextChunkSize int
}

// Snapshot owns one locally encrypted, locally root-computed publication
// transaction. PrepareBinding and BuildDataset perform no remote I/O.
type Snapshot struct {
	builder      *builder
	graph        *recordingGraph
	blocks       *recordingBlocks
	remoteGraph  CandidatePublisher
	remoteBlocks BlockWriter
	mu           sync.Mutex
	sealed       bool
	published    bool
}

func NewSnapshot(options SnapshotOptions) (*Snapshot, error) {
	if options.LocalBlocks == nil || options.RemoteGraph == nil || options.RemoteBlocks == nil {
		return nil, fmt.Errorf("encrypted UnixFS snapshot local and remote capabilities are required")
	}
	graph, err := newRecordingGraph(options.Backend)
	if err != nil {
		return nil, err
	}
	blocks := &recordingBlocks{local: options.LocalBlocks, seen: make(map[string]struct{})}
	builder, err := newBuilder(builderOptions{Graph: graph, Blocks: blocks, PlaintextChunkSize: options.PlaintextChunkSize})
	if err != nil {
		return nil, err
	}
	return &Snapshot{
		builder: builder, graph: graph, blocks: blocks,
		remoteGraph: options.RemoteGraph, remoteBlocks: options.RemoteBlocks,
	}, nil
}

func (s *Snapshot) PrepareBinding(ctx context.Context, request BindingSource) (PreparedBinding, error) {
	if s == nil || s.builder == nil {
		return PreparedBinding{}, fmt.Errorf("encrypted UnixFS snapshot is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return PreparedBinding{}, fmt.Errorf("encrypted UnixFS snapshot is sealed for publication")
	}
	return s.builder.PrepareBinding(ctx, request)
}

func (s *Snapshot) BuildDataset(ctx context.Context, request DatasetBuildRequest) (DatasetBuildResult, error) {
	if s == nil || s.builder == nil {
		return DatasetBuildResult{}, fmt.Errorf("encrypted UnixFS snapshot is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return DatasetBuildResult{}, fmt.Errorf("encrypted UnixFS snapshot is sealed for publication")
	}
	return s.builder.BuildDataset(ctx, request)
}

// Publish uploads the exact local ciphertext blocks, then replays graph
// objects child-before-parent. A Gateway result is accepted only when it is
// byte-for-byte/root-for-root identical to local computation.
func (s *Snapshot) Publish(ctx context.Context) error {
	if s == nil || s.builder == nil || s.graph == nil || s.blocks == nil {
		return fmt.Errorf("encrypted UnixFS snapshot is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.published {
		return nil
	}
	plan, err := s.seal()
	if err != nil {
		return err
	}
	if err := plan.Persist(ctx, s.remoteBlocks, s.remoteGraph); err != nil {
		return fmt.Errorf("publish encrypted UnixFS snapshot: %w", err)
	}
	s.published = true
	return nil
}

// Freeze seals the same local objects used by Publish and retains them for
// later replay. Only ciphertext, public authentication data and CIDs leave
// the ephemeral snapshot. No plaintext names or encryption keys are persisted.
func (s *Snapshot) Freeze(ctx context.Context, directory string) error {
	if s == nil || s.builder == nil {
		return fmt.Errorf("encrypted UnixFS snapshot is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	plan, err := s.seal()
	if err != nil {
		return err
	}
	return writeplan.Freeze(ctx, directory, plan)
}

func (s *Snapshot) seal() (writeplan.Plan, error) {
	s.sealed = true
	if len(s.graph.operations) == 0 {
		return writeplan.Plan{}, fmt.Errorf("encrypted snapshot has no prepared Root")
	}
	plan := writeplan.Plan{Root: cid.MustParse(s.graph.operations[len(s.graph.operations)-1].Root), Candidates: s.graph.operations}
	for _, key := range s.blocks.keys {
		plan.Blocks = append(plan.Blocks, writeplan.Block{CID: key, Read: func(ctx context.Context) ([]byte, error) { return s.blocks.local.Get(ctx, key) }})
	}
	return plan, nil
}

type recordingBlocks struct {
	local SnapshotBlockStore
	keys  []cid.Cid
	seen  map[string]struct{}
}

func (s *recordingBlocks) Put(ctx context.Context, body []byte) (cid.Cid, error) {
	key, err := s.local.Put(ctx, body)
	if err != nil {
		return cid.Undef, err
	}
	if _, ok := s.seen[key.KeyString()]; !ok {
		s.seen[key.KeyString()] = struct{}{}
		s.keys = append(s.keys, key)
	}
	return key, nil
}

func (s *recordingBlocks) PutWithCodec(ctx context.Context, body []byte, codec uint64) (cid.Cid, error) {
	key, err := s.local.PutWithCodec(ctx, body, codec)
	if err != nil {
		return cid.Undef, err
	}
	if _, ok := s.seen[key.KeyString()]; !ok {
		s.seen[key.KeyString()] = struct{}{}
		s.keys = append(s.keys, key)
	}
	return key, nil
}

type recordingGraph struct {
	engine     *engine.Engine
	profile    maltcid.ProfileID
	operations []protocol.AuthenticationCandidate
	seen       map[string]bool
}

func newRecordingGraph(backend maltcid.BackendKind) (*recordingGraph, error) {
	var scheme interface {
		commitment.Backend
		ProfileID() maltcid.ProfileID
	}
	var profile maltcid.ProfileID
	var err error
	switch backend {
	case maltcid.BackendKindKZG:
		scheme, err = kzg.NewScheme()
		profile = maltcid.KZG4096
	case maltcid.BackendKindIPA:
		scheme, err = ipa.NewCommitterScheme(ipa.ProfileCompact)
		profile = maltcid.IPA256
	default:
		return nil, fmt.Errorf("encrypted UnixFS snapshot requires a supported MALT backend, got %q", backend)
	}
	if err != nil {
		return nil, err
	}
	profiles := engine.NewRegistry()
	if err := profiles.Register(scheme); err != nil {
		return nil, err
	}
	return &recordingGraph{engine: engine.New(profiles), profile: profile, seen: make(map[string]bool)}, nil
}

var _ GraphWriter = (*recordingGraph)(nil)

// CandidatePublisher stores an exact locally computed authentication candidate.
// Publication is independent of locally accepted roots.
type CandidatePublisher interface {
	MaterializeAuthentication(context.Context, protocol.AuthenticationCandidate) (cid.Cid, error)
}

func (g *recordingGraph) CreateStagedRoot(ctx context.Context, bindings map[string]string) (cid.Cid, error) {
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: g.profile}}
	names := make([]string, 0, len(bindings))
	for name := range bindings {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		target, err := cid.Decode(bindings[name])
		if err != nil {
			return cid.Undef, err
		}
		selector := []byte(name)
		if name == "@payload" {
			selector = []byte("@payload")
		}
		state.Entries = append(state.Entries, engine.Entry{Label: selector, Target: target})
	}
	return g.record(ctx, state)
}
func (g *recordingGraph) CreatePositionalPayload(ctx context.Context, chunks []cid.Cid, payload cid.Cid) (cid.Cid, error) {
	state := engine.State{Descriptor: maltcid.RootDescriptor{DerivationProfile: uint8(derivation.Direct), Layout: maltcid.List, Profile: g.profile}, PayloadCID: payload}
	for i, target := range chunks {
		state.Entries = append(state.Entries, engine.Entry{Label: coordinate.EncodeIndex(uint64(i)), Target: target})
	}
	return g.record(ctx, state)
}
func (g *recordingGraph) record(ctx context.Context, state engine.State) (cid.Cid, error) {
	candidate, err := authentication.Prepare(ctx, g.engine, state)
	if err != nil {
		return cid.Undef, err
	}
	root := cid.MustParse(candidate.Root)
	if !g.seen[root.KeyString()] {
		g.seen[root.KeyString()] = true
		g.operations = append(g.operations, candidate)
	}
	return root, nil
}
