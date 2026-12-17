package embedded

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
)

// CacheLayerStats reports bounded retained data estimates, not allocator RSS.
type CacheLayerStats struct {
	Capacity  uint64 `json:"capacity_bytes"`
	Bytes     uint64 `json:"retained_bytes"`
	Entries   uint64 `json:"entries"`
	Hits      uint64 `json:"hits"`
	Misses    uint64 `json:"misses"`
	PeakBytes uint64 `json:"peak_retained_bytes"`
}
type AuthenticationCacheStats struct {
	Nodes       CacheLayerStats `json:"nodes"`
	Openings    CacheLayerStats `json:"openings"`
	Preparation CacheLayerStats `json:"preparation"`
	Query       CacheLayerStats `json:"query"`
	Writers     CacheLayerStats `json:"writers"`
}
type cacheItem struct {
	key   string
	value any
	bytes uint64
}
type boundedAuthCache struct {
	mu                            sync.Mutex
	capacity, bytes, hits, misses uint64
	peakBytes                     uint64
	items                         map[string]*list.Element
	lru                           *list.List
}

func newBoundedAuthCache(capacity uint64) *boundedAuthCache {
	return &boundedAuthCache{capacity: capacity, items: make(map[string]*list.Element), lru: list.New()}
}
func (c *boundedAuthCache) get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.items[key]
	if e == nil {
		c.misses++
		return nil, false
	}
	c.hits++
	c.lru.MoveToFront(e)
	return e.Value.(cacheItem).value, true
}
func (c *boundedAuthCache) put(key string, value any, bytes uint64) {
	bytes += uint64(len(key) + 96)
	c.mu.Lock()
	defer c.mu.Unlock()
	if bytes > c.capacity || c.items[key] != nil {
		return
	}
	for c.bytes > c.capacity-bytes {
		e := c.lru.Back()
		item := e.Value.(cacheItem)
		delete(c.items, item.key)
		c.bytes -= item.bytes
		c.lru.Remove(e)
	}
	c.items[key] = c.lru.PushFront(cacheItem{key, value, bytes})
	c.bytes += bytes
	c.peakBytes = max(c.peakBytes, c.bytes)
}
func (c *boundedAuthCache) stats() CacheLayerStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CacheLayerStats{Capacity: c.capacity, Bytes: c.bytes, Entries: uint64(len(c.items)), Hits: c.hits, Misses: c.misses, PeakBytes: c.peakBytes}
}
func (c *boundedAuthCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = make(map[string]*list.Element)
	c.lru.Init()
	c.bytes = 0
	c.peakBytes = 0
	c.hits = 0
	c.misses = 0
}
func (c *AuthenticationCache) Stats() AuthenticationCacheStats {
	c.mu.Lock()
	nodes := CacheLayerStats{Capacity: c.capacity, Bytes: c.bytes, Entries: uint64(len(c.nodes)), Hits: c.hits, Misses: c.misses}
	c.mu.Unlock()
	return AuthenticationCacheStats{Nodes: nodes, Openings: c.openings.stats(), Preparation: c.preparation.stats(), Query: c.query.stats(), Writers: c.writers.stats()}
}

// Reset is for quiescent benchmark boundaries. Concurrent requests may populate
// a layer again; callers must stop serving before establishing a cold phase.
func (c *AuthenticationCache) Reset() {
	c.mu.Lock()
	c.roots = make(map[string]*list.Element)
	c.nodes = make(map[string]*sharedAuthenticationNode)
	c.lru.Init()
	c.bytes = 0
	c.hits = 0
	c.misses = 0
	c.mu.Unlock()
	c.preparation.clear()
	c.ResetProofs()
	c.writers.clear()
}
func (c *AuthenticationCache) ResetProofs() {
	c.query.clear()
	c.openings.clear()
}

func (c *AuthenticationCache) ResetPreparation() {
	c.preparation.clear()
	c.ResetProofs()
}

// Each backend instance is an explicit context. A root alone cannot identify
// alternative injected parameter sets. Complete vector hashing prevents a hit
// on a valid witness from concealing corrupt off-index cells supplied later.
type preparedBackend struct {
	commitment.Backend
	prover    commitment.PreparedProver
	serviceID uint64
	profile   maltcid.ProfileID
	context   string
	cache     *boundedAuthCache
	openings  *boundedAuthCache
	ctx       context.Context
}

func (b *preparedBackend) ProfileID() maltcid.ProfileID { return b.profile }
func (b *preparedBackend) PrepareOpening(root commitment.Value, cells []commitment.Cell) (commitment.Opening, error) {
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	finish := observability.Start(b.ctx, observability.PhaseOpeningPreparation)
	defer finish(0, 0, 0)
	// A disabled cache has no admission work or witness-key hashing to perform.
	var key string
	if b.cache.capacity != 0 || b.openings.capacity != 0 {
		hash := sha256.New()
		var width [8]byte
		binary.BigEndian.PutUint64(width[:], uint64(len(cells)))
		hash.Write(width[:])
		for _, cell := range cells {
			binary.BigEndian.PutUint64(width[:], uint64(len(cell)))
			hash.Write(width[:])
			hash.Write(cell)
		}
		key = b.context + root.String() + string(hash.Sum(nil))
	}
	if b.cache.capacity != 0 {
		started := time.Now()
		if cached, hit := b.cache.get(key); hit {
			recordAuthenticationPhase(b.ctx, observability.PhaseAuthenticationPreparationHit, started, 1)
			return b.wrapOpening(key, cached.(commitment.Opening)), nil
		}
	}
	started := time.Now()
	prepared, err := b.prover.PrepareOpening(root, cells)
	recordAuthenticationPhase(b.ctx, observability.PhaseAuthenticationPreparation, started, 1)
	if err != nil {
		return nil, err
	}
	if prepared == nil || !prepared.Root().Equals(root) {
		return nil, commitment.ErrInvalidCommitment
	}
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	// Preparation entries are untrusted computational state, keyed by the full
	// witness and backend context. Caching does not authenticate them. Clients
	// verify all resulting evidence against their independently selected Root.
	if b.cache.capacity != 0 {
		if sized, ok := prepared.(commitment.SizedOpening); ok {
			b.cache.put(key, prepared, sized.RetainedBytes())
		}
	}
	return b.wrapOpening(key, prepared), nil
}

func (b *preparedBackend) wrapOpening(key string, prepared commitment.Opening) commitment.Opening {
	prepared = observability.ObserveOpening(b.ctx, prepared)
	if b.openings.capacity == 0 {
		return prepared
	}
	// Scope service instances may share the process LRU across store lifetimes.
	return &cachedOpening{Opening: prepared, key: fmt.Sprintf("%d/%s", b.serviceID, key), cache: b.openings}
}

type cachedOpening struct {
	commitment.Opening
	key   string
	cache *boundedAuthCache
}

type openingResult struct {
	cell  commitment.Cell
	proof []byte
}

func (o *cachedOpening) Open(index uint64) (commitment.Cell, []byte, error) {
	var suffix [8]byte
	binary.BigEndian.PutUint64(suffix[:], index)
	key := o.key + string(suffix[:])
	if cached, ok := o.cache.get(key); ok {
		result := cached.(openingResult)
		return bytes.Clone(result.cell), bytes.Clone(result.proof), nil
	}
	cell, proof, err := o.Opening.Open(index)
	if err == nil {
		o.cache.put(key, openingResult{bytes.Clone(cell), bytes.Clone(proof)}, uint64(len(cell))+uint64(len(proof))+48)
	}
	return cell, proof, err
}

func (s *Service) authenticationEngine(ctx context.Context) (*engine.Engine, error) {
	profiles := engine.NewRegistry()
	for _, scheme := range s.backends {
		p, ok := scheme.(engine.Profile)
		if !ok {
			return nil, fmt.Errorf("backend has no exact profile")
		}
		registered := observability.ObserveBackend(ctx, scheme, p.ProfileID())
		if prover, ok := scheme.(commitment.PreparedProver); ok {
			registered = &preparedBackend{
				Backend: registered.(commitment.Backend), prover: prover, profile: p.ProfileID(), ctx: ctx,
				serviceID: s.cacheID,
				context:   fmt.Sprintf("%d/%T/%p/", p.ProfileID(), scheme, scheme),
				cache:     s.authenticationCache.preparation, openings: s.authenticationCache.openings,
			}
		}
		if err := profiles.Register(registered); err != nil {
			return nil, err
		}
	}
	return engine.New(profiles), nil
}
func (s *Service) authenticationQueryKey(q protocol.AuthenticationRequest) (string, error) {
	encoded, err := json.Marshal(q)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/%s/%s", s.authenticationCacheNamespace(), s.authenticationBackendContext(), encoded), nil
}
func (s *Service) authenticationBackendContext() string {
	contexts := []string{}
	for _, scheme := range s.backends {
		contexts = append(contexts, fmt.Sprintf("%T/%p", scheme, scheme))
	}
	sort.Strings(contexts)
	// Backends may differ between independently injected services.
	return strings.Join(contexts, ";")
}

// Distinct service instances can share a bounded cache while using the same
// scope name/backend against different stores. A monotonically allocated ID
// prevents both cross-store hits and pointer-address reuse after Close.
func (s *Service) authenticationCacheNamespace() string {
	return fmt.Sprintf("%d/%s", s.cacheID, s.typedNamespace())
}
