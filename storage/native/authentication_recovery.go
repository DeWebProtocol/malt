package embedded

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-core/auth/arcset/materializer"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

const (
	PersistAuth                            = "persist-auth"
	RebuildAuth                            = "rebuild-auth"
	defaultAuthenticationCacheBytes uint64 = 64 << 20
	maxAuthenticationRecoveryWork   uint64 = 1_000_000
)

// WithAuthenticationStorage selects durable-node policy for typed candidates.
func WithAuthenticationStorage(mode string) Option {
	return func(o *options) { o.authenticationStorage = mode }
}
func WithAuthenticationCacheBytes(n uint64) Option {
	return func(o *options) { o.authenticationCacheBytes = n }
}

type recoveredNodes struct {
	values map[string][]commitment.Cell
	budget arctable.WorkBudget
}

func (n *recoveredNodes) GetNode(ctx context.Context, ref maltcid.NodeRef) ([]commitment.Cell, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := ref.Bytes()
	if err != nil {
		return nil, err
	}
	cells, ok := n.values[string(key)]
	if !ok {
		return nil, materializer.ErrIncomplete
	}
	return commitment.CloneCells(cells), nil
}
func (n *recoveredNodes) PutNode(ctx context.Context, ref maltcid.NodeRef, cells []commitment.Cell) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if n.budget != nil {
		if err := n.budget.Spend(1); err != nil {
			return err
		}
	}
	key, err := ref.Bytes()
	if err != nil {
		return err
	}
	n.values[string(key)] = commitment.CloneCells(cells)
	return nil
}

type recoveredArcSet struct {
	root  string
	state engine.State
	nodes *recoveredNodes
	bytes uint64
}
type sharedAuthenticationNode struct {
	cells      []commitment.Cell
	references uint64
	bytes      uint64
}

// AuthenticationCache bounds process-wide authentication state and opening results. Root entries
// are instance/scope-qualified; immutable vectors can share storage after Root validation.
type AuthenticationCache struct {
	mu                           sync.Mutex
	capacity, bytes              uint64
	hits, misses                 uint64
	preparation, query, openings *boundedAuthCache
	writers                      *boundedAuthCache
	roots                        map[string]*list.Element
	nodes                        map[string]*sharedAuthenticationNode
	lru                          *list.List
}

func NewAuthenticationCache(capacity uint64) *AuthenticationCache {
	return NewAuthenticationCacheWithOpeningBudget(capacity, 0)
}

// NewAuthenticationCacheWithOpeningBudget assigns a separate byte budget to single-index proofs.
func NewAuthenticationCacheWithOpeningBudget(capacity, openingBytes uint64) *AuthenticationCache {
	return newAuthenticationCache(capacity-capacity/4, capacity/4, openingBytes)
}
func newAuthenticationCache(proofCapacity, writerCapacity, openingBytes uint64) *AuthenticationCache {
	return &AuthenticationCache{
		capacity:    proofCapacity / 3,
		preparation: newBoundedAuthCache(proofCapacity / 3),
		query:       newBoundedAuthCache(proofCapacity - 2*(proofCapacity/3)),
		writers:     newBoundedAuthCache(writerCapacity),
		openings:    newBoundedAuthCache(openingBytes),
		roots:       make(map[string]*list.Element),
		nodes:       make(map[string]*sharedAuthenticationNode),
		lru:         list.New(),
	}
}

func (c *AuthenticationCache) get(key string) *recoveredArcSet {
	c.mu.Lock()
	defer c.mu.Unlock()
	item := c.roots[key]
	if item == nil {
		c.misses++
		return nil
	}
	c.hits++
	c.lru.MoveToFront(item)
	return item.Value.(*recoveredArcSet)
}
func (c *AuthenticationCache) put(entry *recoveredArcSet) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.capacity == 0 || c.roots[entry.root] != nil {
		return
	}
	// Account retained inputs as well as immutable vector storage. Shared node
	// identities are counted once across outer Roots within this execution scope.
	entry.bytes = uint64(len(entry.root) + len(entry.state.PayloadCID.Bytes()) + 128)
	for key := range entry.nodes.values {
		entry.bytes += uint64(len(key) + 64)
	}
	for _, b := range entry.state.Entries {
		entry.bytes += uint64(len(b.Label) + len(b.Target.Bytes()) + 96)
	}
	needed := entry.bytes
	for key, cells := range entry.nodes.values {
		if c.nodes[key] != nil {
			continue
		}
		size := uint64(len(key) + len(cells)*24 + 64)
		for _, cell := range cells {
			size += uint64(len(cell))
		}
		needed += size
	}
	if needed > c.capacity {
		return
	}
	for c.bytes+needed > c.capacity && c.lru.Len() > 0 {
		c.remove(c.lru.Back())
	}
	// Eviction can remove nodes formerly shared by this entry; recompute costs.
	for key, cells := range entry.nodes.values {
		node := c.nodes[key]
		if node == nil {
			size := uint64(len(key) + len(cells)*24 + 64)
			for _, cell := range cells {
				size += uint64(len(cell))
			}
			node = &sharedAuthenticationNode{cells: cells, bytes: size}
			c.nodes[key] = node
			c.bytes += size
		}
		node.references++
		entry.nodes.values[key] = node.cells
	}
	entry.nodes.budget = nil
	c.bytes += entry.bytes
	c.roots[entry.root] = c.lru.PushFront(entry)
	for c.bytes > c.capacity && c.lru.Len() > 0 {
		c.remove(c.lru.Back())
	}
}
func (c *AuthenticationCache) remove(item *list.Element) {
	entry := item.Value.(*recoveredArcSet)
	delete(c.roots, entry.root)
	c.lru.Remove(item)
	c.bytes -= entry.bytes
	for key := range entry.nodes.values {
		node := c.nodes[key]
		node.references--
		if node.references == 0 {
			c.bytes -= node.bytes
			delete(c.nodes, key)
		}
	}
}

func recordAuthenticationPhase(ctx context.Context, phase observability.Phase, start time.Time, items uint64) {
	observability.Record(ctx, observability.Sample{Phase: phase, DurationNS: uint64(time.Since(start).Nanoseconds()), Operations: 1, Items: items})
}

// authenticationNodes restores one ArcSet at a time, not the reachable graph.
// Cache state is disposable. Only a successful exact-Root rebuild enters it.
func (s *Service) authenticationNodes(ctx context.Context, root cid.Cid, budget arctable.WorkBudget) (materializer.NodeLookup, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.authenticationStorage == RebuildAuth {
		if w := s.cachedWriter(root); w != nil {
			recordAuthenticationPhase(ctx, observability.PhaseAuthenticationNodeHit, time.Now(), 1)
			return w.Nodes()
		}
	}
	// Complete candidate installation has already validated and admitted its
	// vectors. Reuse that cache even when the separate Writer budget is zero.
	if cached := s.authenticationCache.get(s.authenticationCacheKey(root)); cached != nil {
		recordAuthenticationPhase(ctx, observability.PhaseAuthenticationNodeHit, time.Now(), 1)
		return cached.nodes, nil
	}
	if s.authenticationStorage == RebuildAuth {
		w, err := s.authenticationWriterWithBudget(ctx, root, budget)
		if err != nil {
			return nil, err
		}
		return w.Nodes()
	}
	return &persistentAuthenticationNodes{service: s, root: root, budget: budget}, nil
}

// retainInstalledAuthentication admits only a successfully installed, verified
// candidate. It is called after the relation commit (after the atomic commit
// for a batch). Eviction changes performance, never durability or publication.
func (s *Service) retainInstalledAuthentication(candidate protocol.AuthenticationCandidate) {
	if s.authenticationCache == nil || s.authenticationCache.capacity == 0 {
		return
	}
	root := cid.MustParse(candidate.Root)
	state := candidate.State
	state.Entries = make([]engine.Entry, len(candidate.State.Entries))
	for i, entry := range candidate.State.Entries {
		state.Entries[i] = engine.Entry{Label: bytes.Clone(entry.Label), Target: entry.Target}
	}
	nodes := &recoveredNodes{values: make(map[string][]commitment.Cell, len(candidate.Nodes))}
	for _, node := range candidate.Nodes {
		cells := make([]commitment.Cell, len(node.Cells))
		for i, cell := range node.Cells {
			cells[i] = commitment.NewCell(cell)
		}
		nodes.values[string(node.Reference)] = cells
	}
	s.authenticationCache.put(&recoveredArcSet{root: s.authenticationCacheKey(root), state: state, nodes: nodes})
}

func (s *Service) authenticationCacheKey(root cid.Cid) string {
	return s.authenticationCacheNamespace() + "/" + root.KeyString()
}

func (s *Service) recoverAuthenticationNodes(ctx context.Context, root cid.Cid, budget arctable.WorkBudget) (materializer.NodeLookup, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if budget == nil {
		budget = newMaterializationTraversalBudget(maxAuthenticationRecoveryWork)
	}
	if err := budget.Spend(1); err != nil {
		return nil, err
	}
	if cached := s.authenticationCache.get(s.authenticationCacheKey(root)); cached != nil {
		recordAuthenticationPhase(ctx, observability.PhaseAuthenticationNodeHit, time.Now(), 1)
		if s.authenticationStorage == PersistAuth {
			if err := s.persistRecoveredNodes(ctx, cached.nodes); err != nil {
				return nil, err
			}
		}
		return cached.nodes, nil
	}
	started := time.Now()
	arcs, err := s.typedSnapshot(ctx, root, budget)
	if err != nil {
		return nil, err
	}
	state, err := decodeTypedState(root, arcs)
	if err != nil {
		return nil, err
	}
	recordAuthenticationPhase(ctx, observability.PhaseAuthenticationRecovery, started, uint64(len(state.Entries)))
	return s.rebuildAuthenticationState(ctx, root, state, budget)
}

func (s *Service) rebuildAuthenticationState(ctx context.Context, root cid.Cid, state engine.State, budget arctable.WorkBudget) (materializer.NodeLookup, error) {
	if err := budget.Spend(uint64(len(state.Entries))); err != nil {
		return nil, err
	}
	nodes := &recoveredNodes{values: make(map[string][]commitment.Cell), budget: budget}
	started := time.Now()
	rebuilt, err := s.engine.Build(ctx, state, nodes)
	recordAuthenticationPhase(ctx, observability.PhaseAuthenticationRebuild, started, uint64(len(nodes.values)))
	if err != nil {
		return nil, err
	}
	started = time.Now()
	if !rebuilt.Equals(root) {
		return nil, fmt.Errorf("recovered authentication state does not match selected Root %s", root)
	}
	recordAuthenticationPhase(ctx, observability.PhaseAuthenticationRootCheck, started, 1)
	if s.authenticationStorage == PersistAuth {
		if err := s.persistRecoveredNodes(ctx, nodes); err != nil {
			return nil, err
		}
	}
	entry := &recoveredArcSet{root: s.authenticationCacheKey(root), state: state, nodes: nodes}
	s.authenticationCache.put(entry)
	return nodes, nil
}

func (s *Service) materializeAuthenticationNodes(ctx context.Context, candidate protocol.AuthenticationCandidate) error {
	if s.authenticationStorage == RebuildAuth {
		// Do not populate the read cache before the relation version commits.
		return authentication.ValidateCandidate(ctx, s.engine, candidate)
	}
	return authentication.Materialize(ctx, s.engine, candidate, s.authNodes())
}

// A change from RebuildAuth to PersistAuth can encounter relation-only Roots.
// Persist missing derived nodes after rebuilding and checking the selected Root.
type persistentAuthenticationNodes struct {
	service   *Service
	root      cid.Cid
	budget    arctable.WorkBudget
	recovered materializer.NodeLookup
}

func (n *persistentAuthenticationNodes) GetNode(ctx context.Context, ref maltcid.NodeRef) ([]commitment.Cell, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	encoded, err := ref.Bytes()
	if err != nil {
		return nil, err
	}
	cacheKey := n.service.authenticationCacheNamespace() + "/node/" + string(encoded)
	if cached := n.service.authenticationCache.get(cacheKey); cached != nil {
		recordAuthenticationPhase(ctx, observability.PhaseAuthenticationNodeHit, time.Now(), 1)
		return cached.nodes.GetNode(ctx, ref)
	}
	if n.recovered != nil {
		return n.recovered.GetNode(ctx, ref)
	}
	cells, err := n.service.authNodes().GetNode(ctx, ref)
	if err == nil {
		// Nodes are untrusted materialization; every generated opening is checked against its Root.
		n.service.authenticationCache.put(&recoveredArcSet{root: cacheKey, nodes: &recoveredNodes{values: map[string][]commitment.Cell{string(encoded): commitment.CloneCells(cells)}}})
		return cells, nil
	}
	if !errors.Is(err, materializer.ErrIncomplete) && !arctable.IsNotFound(err) {
		return nil, err
	}
	recovered, rebuildErr := n.service.recoverAuthenticationNodes(ctx, n.root, n.budget)
	if rebuildErr != nil {
		return nil, rebuildErr
	}
	n.recovered = recovered
	return recovered.GetNode(ctx, ref)
}
func (s *Service) persistRecoveredNodes(ctx context.Context, nodes *recoveredNodes) error {
	for key, cells := range nodes.values {
		ref, err := maltcid.ParseNodeRef([]byte(key))
		if err != nil {
			return err
		}
		if err := s.authNodes().PutNode(ctx, ref, cells); err != nil {
			return err
		}
	}
	return nil
}
func WithAuthenticationCache(cache *AuthenticationCache) Option {
	return func(o *options) { o.authenticationCache = cache }
}
