// Package versioned provides a versioned ArcTable implementation using a KVStore.
// Each version stores one immutable block containing its parent and modified
// arcs. Resolution walks the parent chain to find arc entries.
//
// Bloom Filter: Uses BloomCache component for fast negative lookups.
//
// Concurrency: This implementation is inherently concurrency-safe because each update
// creates a new version with its own immutable block key.
package versioned

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"

	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/bloom"
	"github.com/dewebprotocol/malt-client/storage/arctable/keyspace"
	"github.com/dewebprotocol/malt-client/storage/arctable/lineage"
	"github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

// ErrVersionChainCycle indicates corrupt version metadata whose parent links
// do not form a DAG. Chains have no fixed depth limit; context cancellation
// remains the caller-controlled work bound.
var ErrVersionChainCycle = errors.New("version chain contains a cycle")

// ArcTable is a versioned ArcTable implementation with namespace-based isolation.
// Each version stores its modified arcs and parent in one immutable block.
type ArcTable struct {
	views               kvstore.KVStore
	scope               *scopeStorage
	viewLock            *viewLockEntry
	sweptGeneration     uint64
	kv                  kvstore.KVStore
	bloomManager        *arctable.BloomFilterManager
	materializedParents bool
}

var _ arctable.MaterializedRootIndex = (*ArcTable)(nil)

// SupportsConcurrentBranches reports that versioned ArcTable preserves
// multiple children from the same parent root.
func (e *ArcTable) SupportsConcurrentBranches() bool {
	return true
}

// NewArcTable creates a new versioned ArcTable with the given KVStore and optional configuration.
// Bloom filter is disabled by default; use WithBloomCache to enable it.
//
// Example usage:
//
//	// Simple: use defaults
//	arctable, _ := versioned.NewArcTable(versioned.WithKVStore(kv))
//
//	// With bloom cache
//	arctable, _ := versioned.NewArcTable(
//	    versioned.WithKVStore(kv),
//	    versioned.WithBloomCache(bloomCache),
//	)
func NewArcTable(opts ...Option) (*ArcTable, error) {
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}

	if o.kv == nil {
		return nil, fmt.Errorf("KVStore is required")
	}
	views := o.kv
	if o.scope != nil {
		if o.scope.namespace == "" || o.scope.views == nil || o.scope.packed == nil {
			return nil, fmt.Errorf("scope storage requires a namespace, view index and packed store")
		}
		views = o.scope.views
	}
	table := &ArcTable{views: views, scope: o.scope,
		kv:                  o.kv,
		bloomManager:        arctable.NewBloomFilterManager(o.bloomCache),
		materializedParents: o.materializedParents,
	}
	if o.scope != nil {
		entry, release := completeViewLocks.retain(o.scope.namespace)
		table.viewLock = entry
		runtime.AddCleanup(table, func(drop func()) { drop() }, release)
	}
	return table, nil
}

// CreateNamespace creates a new namespace with custom bloom configuration.
func (e *ArcTable) CreateNamespace(ctx context.Context, namespace string, cfg *bloom.NamespaceConfig) error {
	if !e.bloomManager.Enabled() {
		return fmt.Errorf("bloom cache not configured")
	}
	return e.bloomManager.CreateNamespace(ctx, namespace, cfg)
}

// MightContain checks if a path might exist in a namespace using bloom filter.
// Returns false if the path definitely doesn't exist.
// Returns true if the path might exist (need to call Get to verify).
func (e *ArcTable) MightContain(ctx context.Context, namespace string, path arcset.Path) bool {
	if !e.bloomManager.Enabled() {
		return true // Bloom disabled
	}
	return e.bloomManager.MightContain(ctx, namespace, path.String())
}

// MightContainBatch checks multiple paths at once using bloom filter.
func (e *ArcTable) MightContainBatch(ctx context.Context, namespace string, paths []arcset.Path) map[arcset.Path]bool {
	result := make(map[arcset.Path]bool, len(paths))

	if !e.bloomManager.Enabled() {
		for _, p := range paths {
			result[p] = true
		}
		return result
	}

	pathStrings := make([]string, len(paths))
	for i, path := range paths {
		pathStrings[i] = path.String()
	}
	batchResult, err := e.bloomManager.MightContainBatch(ctx, namespace, pathStrings)
	if err != nil {
		for _, p := range paths {
			result[p] = true
		}
		return result
	}

	for _, path := range paths {
		result[path] = batchResult[path.String()]
	}
	return result
}

// Get retrieves a single relation, using an exact materialized view when present.
func (e *ArcTable) Get(ctx context.Context, namespace string, version cid.Cid, path arcset.Path) (cid.Cid, error) {
	values, err := e.BatchGet(ctx, namespace, version, []arcset.Path{path})
	if err != nil {
		return cid.Undef, err
	}
	if target, ok := values[path]; ok {
		return target, nil
	}
	return cid.Undef, arcset.ErrNotFound
}

// BatchGet reads each visited lineage block once for all unresolved paths.
func (e *ArcTable) BatchGet(ctx context.Context, namespace string, version cid.Cid, paths []arcset.Path) (map[arcset.Path]cid.Cid, error) {
	release, err := completeViewLocks.acquire(ctx, namespace, false)
	if err != nil {
		return nil, err
	}
	defer release()
	remaining := map[arcset.Path]bool{}
	for path, mightExist := range e.MightContainBatch(ctx, namespace, paths) {
		if mightExist {
			remaining[path] = true
		} else {
			arctable.ObserveLookupTermination(ctx, path, version, 0, arctable.LookupBloomMiss)
		}
	}
	results := map[arcset.Path]cid.Cid{}
	seen := map[string]bool{}
	for depth := 0; len(remaining) > 0; depth++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if seen[version.KeyString()] {
			return nil, ErrVersionChainCycle
		}
		seen[version.KeyString()] = true
		active := make([]arcset.Path, 0, len(remaining))
		for path := range remaining {
			active = append(active, path)
		}
		sort.Slice(active, func(i, j int) bool { return active[i] < active[j] })
		arctable.ObserveLookupVersion(ctx, version, active)
		layer, complete, err := e.readLayer(ctx, namespace, version, active)
		if err != nil {
			return nil, err
		}
		for _, path := range active {
			target, ok := layer.Arcs[path]
			if !ok {
				continue
			}
			reason := arctable.LookupTombstone
			if target.Defined() {
				results[path] = target
				reason = arctable.LookupHit
			}
			arctable.ObserveLookupTermination(ctx, path, version, depth, reason)
			delete(remaining, path)
		}
		if len(remaining) == 0 {
			break
		}
		if !complete {
			arctable.ObserveLookupParentRead(ctx, version, layer.Parent, layer.Parent.Defined())
		}
		if complete || !layer.Parent.Defined() {
			for _, path := range active {
				if remaining[path] {
					arctable.ObserveLookupTermination(ctx, path, version, depth, arctable.LookupMiss)
				}
			}
			break
		}
		version = layer.Parent
	}
	return results, nil
}

// Update stores arcs at a new version and updates the namespace bloom filter.
func (e *ArcTable) Update(ctx context.Context, namespace string, newRoot, parentRoot cid.Cid, arcs arcset.ArcSet) error {
	if parentRoot.Defined() && parentRoot.Equals(newRoot) {
		return ErrVersionChainCycle
	}
	arcMap, err := arcset.ToPathMap(arcs)
	if err != nil {
		return err
	}
	if newRoot.Defined() {
		release, err := materializationLocks.acquire(ctx, materializationLockKey{namespace: namespace, root: newRoot.String()})
		if err != nil {
			return err
		}
		defer release()

		exists, err := e.HasMaterializedRoot(ctx, namespace, newRoot)
		if err != nil {
			return err
		}
		if exists {
			// A MALT root is content-addressed. Once its physical representation is
			// durable, a later A -> B -> A transition is a checkout of the existing
			// A, not permission to rewrite A's parent as B. This also prevents a
			// repeated Update from rewriting its original physical lineage.
			return nil
		}
	}
	if newRoot.Defined() && parentRoot.Defined() {
		release, err := versionGraphLocks.acquire(ctx, materializationLockKey{namespace: namespace})
		if err != nil {
			return err
		}
		defer release()
		checkout := false
		if e.materializedParents {
			present, checkErr := e.HasMaterializedRoot(ctx, namespace, parentRoot)
			if checkErr != nil {
				return checkErr
			}
			if !present {
				return fmt.Errorf("parent version is not materialized")
			}
		} else {
			checkout, err = e.parentLineageContains(ctx, namespace, parentRoot, newRoot)
		}
		if err != nil {
			return err
		}
		if checkout {
			return ErrVersionChainCycle
		}
	}
	encoded, err := (lineage.Block{Parent: parentRoot, Arcs: arcMap}).MarshalBinary()
	if err != nil {
		return err
	}
	batch := e.kv.Batch()
	defer batch.Cancel()
	if err := batch.Put(e.lineageKey(namespace, newRoot), encoded); err != nil {
		return fmt.Errorf("stage lineage block: %w", err)
	}
	addedPaths := make([]string, 0, len(arcMap))
	for _, path := range sortedArcPaths(arcMap) {
		if arcMap[path].Defined() {
			addedPaths = append(addedPaths, path.String())
		}
	}

	// Persist Bloom additions first. A later ArcTable commit failure can only
	// leave false positives, while committing arcs first could leave a durable
	// false negative after restart.
	if e.bloomManager.Enabled() && len(addedPaths) > 0 {
		if err := e.bloomManager.AddBatch(ctx, namespace, addedPaths); err != nil {
			batch.Cancel()
			return fmt.Errorf("failed to update namespace bloom filter: %w", err)
		}
	}

	if err := batch.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit version: %w", err)
	}

	return nil
}

// HasMaterializedRoot is a bounded placement hint. Atomic block presence
// establishes materialization, including empty deltas; actual reads decode and
// validate the block. Do not read a whole version before a Head or cache hit.
func (e *ArcTable) HasMaterializedRoot(ctx context.Context, namespace string, root cid.Cid) (bool, error) {
	if !root.Defined() {
		return false, nil
	}
	present, err := e.kv.Has(ctx, e.lineageKey(namespace, root))
	if err != nil || !present {
		return false, err
	}
	// A second store can publish a HEAD or pin only after this lineage is
	// durable. FSKV can expose an index whose final directory sync failed.
	if e.scope != nil && namespace == e.scope.namespace {
		if err := kvstore.ConfirmDurable(ctx, e.kv); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (e *ArcTable) lineageKey(namespace string, root cid.Cid) []byte {
	if e.scope != nil && namespace == e.scope.namespace && root.Defined() {
		return root.Bytes()
	}
	return keyspace.VersionBlockKey(namespace, root)
}

func (e *ArcTable) parentLineageContains(ctx context.Context, namespace string, parent, target cid.Cid) (bool, error) {
	current := parent
	seen := make(map[string]struct{})
	for current.Defined() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if current.Equals(target) {
			return true, nil
		}
		key := current.String()
		if _, exists := seen[key]; exists {
			return false, ErrVersionChainCycle
		}
		seen[key] = struct{}{}
		next, ok, err := e.parentVersion(ctx, namespace, current)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		current = next
	}
	return false, nil
}

func sortedArcPaths(arcs map[arcset.Path]cid.Cid) []arcset.Path {
	paths := make([]arcset.Path, 0, len(arcs))
	for path := range arcs {
		paths = append(paths, path)
	}
	sort.Slice(paths, func(i, j int) bool { return paths[i].String() < paths[j].String() })
	return paths
}

// GetParent returns the parent version of a given version.
func (e *ArcTable) GetParent(ctx context.Context, namespace string, version cid.Cid) (cid.Cid, error) {
	parent, ok, err := e.parentVersion(ctx, namespace, version)
	if err != nil {
		return cid.Cid{}, err
	}
	if !ok {
		return cid.Undef, nil
	}
	return parent, nil
}

func (e *ArcTable) parentVersion(ctx context.Context, namespace string, version cid.Cid) (cid.Cid, bool, error) {
	block, _, err := e.readBlock(ctx, namespace, version)
	return block.Parent, block.Parent.Defined(), err
}

// Snapshot returns an immutable snapshot of all arcs visible at the given version.
func (e *ArcTable) Snapshot(ctx context.Context, namespace string, version cid.Cid) (arcset.ArcSet, error) {
	return e.snapshot(ctx, namespace, version)
}

// SnapshotWithWorkBudget returns an immutable snapshot while charging every
// physical KV read to budget.
func (e *ArcTable) SnapshotWithWorkBudget(ctx context.Context, namespace string, version cid.Cid, budget arctable.WorkBudget) (arcset.ArcSet, error) {
	if budget == nil {
		return nil, fmt.Errorf("snapshot work budget is nil")
	}
	return e.snapshot(kvstore.WithReadWorkBudget(ctx, budget), namespace, version)
}

func (e *ArcTable) snapshot(ctx context.Context, namespace string, version cid.Cid) (arcset.ArcSet, error) {
	release, err := completeViewLocks.acquire(ctx, namespace, false)
	if err != nil {
		return nil, err
	}
	defer release()
	arcs, err := e.collectFlattenedArcs(ctx, namespace, version)
	if err != nil {
		return nil, err
	}

	snapshot, err := arcset.NewArcSet(arcs)
	if err != nil {
		return nil, err
	}
	return snapshot, nil
}

// collectFlattenedArcs collects all arcs visible at a version (including ancestors).
func (e *ArcTable) collectFlattenedArcs(ctx context.Context, namespace string, version cid.Cid) (map[string]cid.Cid, error) {
	arcs := map[string]cid.Cid{}
	seen := map[arcset.Path]bool{}
	versions := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if versions[version.KeyString()] {
			return nil, ErrVersionChainCycle
		}
		versions[version.KeyString()] = true
		arctable.ObserveLookupVersion(ctx, version, nil)
		layer, complete, err := e.readLayer(ctx, namespace, version, nil)
		if err != nil {
			return nil, err
		}
		for path, target := range layer.Arcs {
			if seen[path] {
				continue
			}
			seen[path] = true
			if target.Defined() {
				arcs[path.String()] = target
			}
		}
		if complete {
			return arcs, nil
		}
		arctable.ObserveLookupParentRead(ctx, version, layer.Parent, layer.Parent.Defined())
		if !layer.Parent.Defined() {
			return arcs, nil
		}
		version = layer.Parent
	}
}

// Iterate returns a streaming iterator over all arcs visible at the given version.
func (e *ArcTable) Iterate(ctx context.Context, namespace string, version cid.Cid) arcset.Iterator {
	release, err := completeViewLocks.acquire(ctx, namespace, false)
	return &chainIterator{release: release, err: err,
		arctable:       e,
		ctx:            ctx,
		namespace:      namespace,
		currentVersion: version,
		seen:           make(map[string]bool),
		seenVersions:   make(map[string]struct{}),
	}
}

// Close releases resources.
func (e *ArcTable) Close() error {
	if bc := e.bloomManager.GetBloomCache(); bc != nil {
		bc.Clear()
	}
	return nil
}

// chainIterator walks the parent chain to iterate all visible arcs.
type chainIterator struct {
	release        func()
	arctable       *ArcTable
	ctx            context.Context
	namespace      string
	currentVersion cid.Cid
	seen           map[string]bool
	seenVersions   map[string]struct{}

	currentBatch map[string]cid.Cid
	currentKeys  []string
	keyIndex     int

	err error
}

func (it *chainIterator) Next() (path arcset.Path, target cid.Cid, ok bool) {
	defer func() {
		if !ok {
			it.Close()
		}
	}()
	for {
		if it.err != nil {
			return "", cid.Cid{}, false
		}
		if err := it.ctx.Err(); err != nil {
			it.err = err
			return "", cid.Cid{}, false
		}

		for it.keyIndex < len(it.currentKeys) {
			path := it.currentKeys[it.keyIndex]
			it.keyIndex++

			if it.seen[path] {
				continue
			}
			it.seen[path] = true
			return arcset.CanonicalizePath(path), it.currentBatch[path], true
		}

		if it.currentVersion == cid.Undef {
			return "", cid.Cid{}, false
		}
		if _, exists := it.seenVersions[it.currentVersion.String()]; exists {
			it.err = ErrVersionChainCycle
			return "", cid.Cid{}, false
		}
		it.seenVersions[it.currentVersion.String()] = struct{}{}

		layer, complete, err := it.arctable.readLayer(it.ctx, it.namespace, it.currentVersion, nil)
		if err != nil {
			it.err = err
			return "", cid.Undef, false
		}
		currentBatch := make(map[string]cid.Cid)
		for path, target := range layer.Arcs {
			if it.seen[path.String()] {
				continue
			}
			if !target.Defined() {
				it.seen[path.String()] = true
				continue
			}
			currentBatch[path.String()] = target
		}
		nextVersion := layer.Parent
		if complete {
			nextVersion = cid.Undef
		}

		it.currentBatch = currentBatch
		it.currentKeys = make([]string, 0, len(currentBatch))
		for path := range currentBatch {
			it.currentKeys = append(it.currentKeys, path)
		}
		it.keyIndex = 0
		it.currentVersion = nextVersion
	}
}

func (it *chainIterator) Err() error {
	return it.err
}

func (it *chainIterator) Close() {
	if it.release != nil {
		it.release()
		it.release = nil
	}
	it.currentVersion = cid.Undef
	it.currentBatch = nil
	it.currentKeys = nil
}
