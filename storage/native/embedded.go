// Package embedded implements the persistent native MALT node over a KV store.
package embedded

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/dewebprotocol/malt-client/storage/materializationcache"
	maltprofile "github.com/dewebprotocol/malt-client/node/profile"
	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/node/prover"
	"github.com/dewebprotocol/malt-client/node/scope"
	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/observed"
	"github.com/dewebprotocol/malt-client/storage/arctable/overwrite"
	"github.com/dewebprotocol/malt-client/storage/arctable/versioned"
	"github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/auth/commitment/kzg"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

var nextAuthenticationCacheID atomic.Uint64

var blobPrefix = []byte("gateway/cas/blob/")
var blobSizePrefix = []byte("gateway/cas/size/")

const maxMaterializationTraversalWork = 10000

type materializationTraversalBudget struct {
	mu             sync.Mutex
	typedNodeReads *materializationTraversalBudget
	limit          uint64
	remaining      uint64
}

func newMaterializationTraversalBudget(limit uint64) *materializationTraversalBudget {
	return &materializationTraversalBudget{limit: limit, remaining: limit}
}

// Dense authentication vectors use a separate request-wide KV-read budget:
// one KZG node requests 4097 coordinates even for a sparse ArcSet. Charging
// these as logical relations would reject a few ordinary sibling directories.
func (b *materializationTraversalBudget) authenticationReads() *materializationTraversalBudget {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.typedNodeReads == nil {
		b.typedNodeReads = newMaterializationTraversalBudget(maxAuthenticationRecoveryWork)
	}
	return b.typedNodeReads
}

func (b *materializationTraversalBudget) Spend(work uint64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if work > b.remaining {
		return &backend.ServiceError{
			Code:    backend.ErrorResourceLimit,
			Message: fmt.Sprintf("materialization traversal work exceeds limit %d", b.limit),
		}
	}
	b.remaining -= work
	return nil
}

type Service struct {
	proofExecutor         prover.Executor
	cacheID               uint64
	scope                 string
	table                 arctable.ArcTable
	engine                *engine.Engine
	kv                    kvstore.KVStore
	arcsets               ScopeStorage
	gate                  ScopeGate
	metrics               *observability.Recorder
	backends              map[maltcid.BackendKind]commitment.Backend
	arcTableMode          string
	closeStore            bool
	authenticationMu      sync.Mutex
	authenticationStorage string
	authenticationCache   *AuthenticationCache
	materializationCache  *materializationcache.Cache
	recoveryWork          uint64
	headTraversalWork     uint64
}

// ScopeGate keeps lifecycle policy in the gateway without adding scope fields
// to MALT protocol profiles.
type ScopeGate interface {
	AcquireReadable(context.Context, string) (func(), error)
	AcquireWritable(context.Context, string) (func(), error)
}

type options struct {
	arcsets                  *ScopeStorage
	proofExecutor            prover.Executor
	authenticationStorage    string
	authenticationCacheBytes uint64
	authenticationCache      *AuthenticationCache
	gate                     ScopeGate
	metrics                  *observability.Recorder
	arcTableMode             string
	backends                 map[maltcid.BackendKind]commitment.Backend
	closeStore               bool
	cache                    *materializationcache.Cache
	writerCacheBytes         *uint64
	recoveryWork             uint64
	headTraversalWork        uint64
}

type Option func(*options)

// WithProofExecutor borrows a shared executor; the composing host owns Close.
func WithProofExecutor(executor prover.Executor) Option {
	return func(value *options) { value.proofExecutor = executor }
}

func WithScopeGate(gate ScopeGate) Option { return func(value *options) { value.gate = gate } }

func WithMetrics(recorder *observability.Recorder) Option {
	return func(value *options) { value.metrics = recorder }
}

func WithArcTableMode(mode string) Option { return func(value *options) { value.arcTableMode = mode } }

// WithHeadMaterializationWork bounds logical traversal work per embedded
// MaterializeHead call. The default is 10,000. Each call gets a fresh budget.
func WithHeadMaterializationWork(limit uint64) Option {
	return func(o *options) { o.headTraversalWork = limit }
}

func WithMaterializationCache(cache *materializationcache.Cache) Option {
	return func(value *options) { value.cache = cache }
}

func WithCommitmentBackend(kind maltcid.BackendKind, scheme commitment.Backend) Option {
	return func(value *options) {
		if value.backends == nil {
			value.backends = make(map[maltcid.BackendKind]commitment.Backend)
		}
		value.backends[kind] = scheme
	}
}

func WithStoreOwnership(owned bool) Option { return func(value *options) { value.closeStore = owned } }

func New(scopeID string, store kvstore.KVStore, opts ...Option) (*Service, error) {
	return Open(context.Background(), scopeID, store, opts...)
}

// Open composes a scope and recovers interrupted view publication before use.
func Open(ctx context.Context, scopeID string, store kvstore.KVStore, opts ...Option) (*Service, error) {
	if scopeID == "" {
		scopeID = "default"
	}
	if store == nil {
		return nil, fmt.Errorf("gateway KV store is nil")
	}
	configured := options{arcTableMode: "versioned", closeStore: true, authenticationStorage: PersistAuth, authenticationCacheBytes: defaultAuthenticationCacheBytes, recoveryWork: maxAuthenticationRecoveryWork, headTraversalWork: maxMaterializationTraversalWork}
	for _, opt := range opts {
		opt(&configured)
	}
	if configured.authenticationStorage == "" {
		configured.authenticationStorage = PersistAuth
	}
	if configured.authenticationStorage != PersistAuth && configured.authenticationStorage != RebuildAuth {
		return nil, fmt.Errorf("unsupported authentication storage %q", configured.authenticationStorage)
	}
	if configured.authenticationStorage == RebuildAuth && configured.arcTableMode != "versioned" {
		return nil, fmt.Errorf("rebuild-auth requires versioned ArcTable")
	}
	if configured.headTraversalWork == 0 {
		return nil, fmt.Errorf("head materialization work must be positive")
	}
	if configured.recoveryWork == 0 {
		return nil, fmt.Errorf("authentication recovery work must be positive")
	}
	if configured.authenticationCache != nil && configured.writerCacheBytes != nil {
		return nil, fmt.Errorf("shared authentication cache owns its writer budget")
	}
	var stores ScopeStorage
	var baseTable arctable.ArcTable
	var err error
	switch configured.arcTableMode {
	case "versioned":
		if configured.arcsets != nil {
			stores = *configured.arcsets
		} else {
			stores = sharedScopeStorage(scopeID, store)
		}
		if err := checkLineageLayout(ctx, store, typedNamespace(scopeID)); err != nil {
			return nil, err
		}
		var v *versioned.ArcTable
		v, err = stores.table(scopeID, store)
		if err == nil {
			err = v.RecoverPacked(ctx)
		}
		baseTable = v
	case "overwrite":
		baseTable, err = overwrite.NewArcTable(overwrite.WithKVStore(store))
	default:
		return nil, fmt.Errorf("unsupported ArcTable mode %q", configured.arcTableMode)
	}
	if err != nil {
		return nil, err
	}
	var table arctable.ArcTable = baseTable
	if configured.metrics != nil {
		table = observed.New(table, configured.metrics)
	}
	if len(configured.backends) == 0 {
		scheme, err := kzg.NewScheme()
		if err != nil {
			return nil, err
		}
		configured.backends = map[maltcid.BackendKind]commitment.Backend{maltcid.BackendKindKZG: scheme}
	}
	profiles := engine.NewRegistry()
	for kind, scheme := range configured.backends {
		profile, ok := scheme.(engine.Profile)
		if !ok {
			return nil, fmt.Errorf("backend %s has no exact authentication profile", kind)
		}
		if err := profiles.Register(profile); err != nil {
			return nil, err
		}
	}
	auth := engine.New(profiles)
	backends := make(map[maltcid.BackendKind]commitment.Backend, len(configured.backends))
	for kind, scheme := range configured.backends {
		backends[kind] = scheme
	}
	if configured.authenticationCache == nil {
		if configured.writerCacheBytes == nil {
			configured.authenticationCache = NewAuthenticationCache(configured.authenticationCacheBytes)
		} else {
			configured.authenticationCache = newAuthenticationCache(configured.authenticationCacheBytes, *configured.writerCacheBytes, 0)
		}
	}
	return &Service{
		proofExecutor: configured.proofExecutor,
		cacheID:       nextAuthenticationCacheID.Add(1), scope: scopeID, table: table, engine: auth,
		kv: store, arcsets: stores, gate: configured.gate, metrics: configured.metrics, backends: backends,
		arcTableMode: configured.arcTableMode, closeStore: configured.closeStore,
		authenticationStorage: configured.authenticationStorage, authenticationCache: configured.authenticationCache,
		materializationCache: configured.cache,
		recoveryWork:         configured.recoveryWork,
		headTraversalWork:    configured.headTraversalWork,
	}, nil
}

func (s *Service) Close() error {
	if s == nil || s.kv == nil || !s.closeStore {
		return nil
	}
	return s.kv.Close()
}

// ValidateMaterializedRoot checks the complete retained typed state at an exact
// Root under request-wide relation and node-read budgets.
func (s *Service) ValidateMaterializedRoot(ctx context.Context, root cid.Cid) error {
	return s.ValidateMaterializedRoots(ctx, []cid.Cid{root})
}

// ValidateMaterializedRoots checks a request's distinct semantic roots under
// one readable lease and one traversal budget. It defensively deduplicates
// roots so non-HTTP callers cannot multiply validation work with repeated CIDs.
func (s *Service) ValidateMaterializedRoots(ctx context.Context, roots []cid.Cid) error {
	return s.validateMaterializedRootsWithBudget(
		ctx,
		roots,
		newMaterializationTraversalBudget(maxMaterializationTraversalWork),
	)
}

func (s *Service) validateMaterializedRootsWithBudget(
	ctx context.Context,
	roots []cid.Cid,
	budget *materializationTraversalBudget,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if budget == nil {
		return fmt.Errorf("materialization traversal budget is required")
	}
	distinct := make([]cid.Cid, 0, len(roots))
	seen := make(map[string]struct{}, len(roots))
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !root.Defined() {
			return fmt.Errorf("materialized root is undefined")
		}
		if _, _, err := maltcid.ParseRoot(root); err != nil {
			return err
		}
		key := root.KeyString()
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		distinct = append(distinct, root)
	}
	if len(distinct) == 0 {
		return nil
	}
	release, err := s.acquireReadable(ctx)
	if err != nil {
		return err
	}
	defer release()
	for _, root := range distinct {
		if err := s.validateMaterializedRoot(ctx, root, budget, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) rootNotMaterialized(root cid.Cid, detail error) error {
	if detail == nil {
		return fmt.Errorf("%w: root %s in scope %q", maltprofile.ErrRootNotMaterialized, root, s.scope)
	}
	return fmt.Errorf("%w: root %s in scope %q: %w", maltprofile.ErrRootNotMaterialized, root, s.scope, detail)
}

func (s *Service) PutBlob(ctx context.Context, data []byte, codec uint64) (cid.Cid, error) {
	release, err := s.acquireWritable(ctx)
	if err != nil {
		s.metrics.ObserveCASPut(0, err)
		return cid.Undef, err
	}
	defer release()
	if codec == 0 {
		codec = cid.Raw
	}
	hash, err := mh.Sum(data, mh.SHA2_256, -1)
	if err != nil {
		s.metrics.ObserveCASPut(0, err)
		return cid.Undef, err
	}
	key := cid.NewCidV1(codec, hash)
	size := make([]byte, 8)
	binary.BigEndian.PutUint64(size, uint64(len(data)))
	batch := s.kv.Batch()
	if err := batch.Put(blobKey(key), append([]byte(nil), data...)); err != nil {
		batch.Cancel()
		s.metrics.ObserveCASPut(0, err)
		return cid.Undef, err
	}
	if err := batch.Put(blobSizeKey(key), size); err != nil {
		batch.Cancel()
		s.metrics.ObserveCASPut(0, err)
		return cid.Undef, err
	}
	if err := batch.Commit(ctx); err != nil {
		batch.Cancel()
		s.metrics.ObserveCASPut(0, err)
		return cid.Undef, err
	}
	s.metrics.ObserveCASPut(len(data), nil)
	return key, nil
}

// PutBlobBatch commits one batch of immutable payloads atomically to the
// embedded KV backend. CID and size sidecars are written in the same KV batch.
func (s *Service) PutBlobBatch(ctx context.Context, blocks []backend.Blob) ([]cid.Cid, error) {
	release, err := s.acquireWritable(ctx)
	if err != nil {
		s.metrics.ObserveCASPut(0, err)
		return nil, err
	}
	defer release()
	results := make([]cid.Cid, len(blocks))
	batch := s.kv.Batch()
	for i, block := range blocks {
		codec := block.Codec
		if codec == 0 {
			codec = cid.Raw
		}
		hash, hashErr := mh.Sum(block.Data, mh.SHA2_256, -1)
		if hashErr != nil {
			batch.Cancel()
			s.metrics.ObserveCASPut(0, hashErr)
			return nil, hashErr
		}
		key := cid.NewCidV1(codec, hash)
		size := make([]byte, 8)
		binary.BigEndian.PutUint64(size, uint64(len(block.Data)))
		if err := batch.Put(blobKey(key), append([]byte(nil), block.Data...)); err != nil {
			batch.Cancel()
			s.metrics.ObserveCASPut(0, err)
			return nil, err
		}
		if err := batch.Put(blobSizeKey(key), size); err != nil {
			batch.Cancel()
			s.metrics.ObserveCASPut(0, err)
			return nil, err
		}
		results[i] = key
	}
	if err := batch.Commit(ctx); err != nil {
		batch.Cancel()
		s.metrics.ObserveCASPut(0, err)
		return nil, err
	}
	for _, block := range blocks {
		s.metrics.ObserveCASPut(len(block.Data), nil)
	}
	return results, nil
}

func (s *Service) GetBlob(ctx context.Context, key cid.Cid) ([]byte, error) {
	return s.getBlob(ctx, key, -1)
}

func (s *Service) GetBlobBounded(ctx context.Context, key cid.Cid, maxBytes int64) ([]byte, error) {
	return s.getBlob(ctx, key, maxBytes)
}

func (s *Service) getBlob(ctx context.Context, key cid.Cid, maxBytes int64) ([]byte, error) {
	release, err := s.acquireReadable(ctx)
	if err != nil {
		s.metrics.ObserveCASGet(0, err)
		return nil, err
	}
	defer release()
	if maxBytes >= 0 {
		rawSize, sizeErr := s.kv.Get(ctx, blobSizeKey(key))
		switch {
		case sizeErr == nil:
			if len(rawSize) != 8 {
				err = fmt.Errorf("stored CAS size metadata is invalid for CID %s", key)
				s.metrics.ObserveCASGet(0, err)
				return nil, err
			}
			if binary.BigEndian.Uint64(rawSize) > uint64(maxBytes) {
				err = &backend.BlobTooLargeError{Limit: maxBytes, Message: "CAS block exceeds compatibility byte limit"}
				s.metrics.ObserveCASGet(0, err)
				return nil, err
			}
		case !errors.Is(sizeErr, kvstore.ErrNotFound):
			s.metrics.ObserveCASGet(0, sizeErr)
			return nil, sizeErr
		default:
			present, hasErr := s.kv.Has(ctx, blobKey(key))
			if hasErr != nil {
				s.metrics.ObserveCASGet(0, hasErr)
				return nil, hasErr
			}
			if !present {
				err = &backend.ServiceError{Code: backend.ErrorNotFound, Message: "CAS block not found"}
				s.metrics.ObserveCASGet(0, err)
				return nil, err
			}
			err = &backend.ServiceError{Code: backend.ErrorUnavailable, Message: "CAS block is missing required size metadata"}
			s.metrics.ObserveCASGet(0, err)
			return nil, err
		}
	}
	data, err := s.kv.Get(ctx, blobKey(key))
	if err != nil {
		if errors.Is(err, kvstore.ErrNotFound) {
			err = &backend.ServiceError{Code: backend.ErrorNotFound, Message: "CAS block not found"}
		}
		s.metrics.ObserveCASGet(0, err)
		return nil, err
	}
	if maxBytes >= 0 && int64(len(data)) > maxBytes {
		err = &backend.BlobTooLargeError{Limit: maxBytes, Message: "CAS block exceeds compatibility byte limit"}
		s.metrics.ObserveCASGet(0, err)
		return nil, err
	}
	actual, err := key.Prefix().Sum(data)
	if err != nil || !actual.Equals(key) {
		err = fmt.Errorf("stored CAS block does not match CID %s", key)
		s.metrics.ObserveCASGet(0, err)
		return nil, err
	}
	s.metrics.ObserveCASGet(len(data), nil)
	return data, nil
}

func (s *Service) HasBlob(ctx context.Context, key cid.Cid) (bool, error) {
	release, err := s.acquireReadable(ctx)
	if err != nil {
		s.metrics.ObserveCASHas(err)
		return false, err
	}
	defer release()
	present, err := s.kv.Has(ctx, blobKey(key))
	s.metrics.ObserveCASHas(err)
	return present, err
}

func (s *Service) acquireReadable(ctx context.Context) (func(), error) {
	if s.gate == nil || scope.HasReadLease(ctx, s.scope) {
		return func() {}, nil
	}
	release, err := s.gate.AcquireReadable(ctx, s.scope)
	return release, scopeServiceError(err)
}

func (s *Service) acquireWritable(ctx context.Context) (func(), error) {
	if s.gate == nil {
		return func() {}, nil
	}
	release, err := s.gate.AcquireWritable(ctx, s.scope)
	return release, scopeServiceError(err)
}

func scopeServiceError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, scope.ErrReadOnly):
		return &backend.ServiceError{Code: backend.ErrorConflict, Message: err.Error()}
	case errors.Is(err, scope.ErrArchived):
		return &backend.ServiceError{Code: backend.ErrorGone, Message: err.Error()}
	case errors.Is(err, scope.ErrNotFound):
		return &backend.ServiceError{Code: backend.ErrorUnavailable, Message: err.Error()}
	default:
		return err
	}
}

func blobKey(key cid.Cid) []byte {
	out := make([]byte, 0, len(blobPrefix)+len(key.Bytes()))
	out = append(out, blobPrefix...)
	return append(out, key.Bytes()...)
}

func blobSizeKey(key cid.Cid) []byte {
	out := make([]byte, 0, len(blobSizePrefix)+len(key.Bytes()))
	out = append(out, blobSizePrefix...)
	return append(out, key.Bytes()...)
}

var (
	_ backend.BlobStore        = (*Service)(nil)
	_ backend.BoundedBlobStore = (*Service)(nil)
)
