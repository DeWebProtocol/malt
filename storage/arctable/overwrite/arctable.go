// Package overwrite provides an ArcTable implementation with overwrite semantics.
// This ArcTable stores arc sets for single-root graphs with namespace-based isolation.
//
// Bloom Filter: Uses BloomCache component for fast negative lookups.
//
// Concurrency Control: This implementation uses mutex for bloom filter synchronization.
// For production deployments, consider using a distributed KVStore backend
// (e.g., TiKV, CockroachDB) that provides transactional guarantees.
package overwrite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/bloom"
	"github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

// ArcTable is an ArcTable with overwrite semantics.
// It uses namespace for namespace isolation, allowing multiple graphs
// to share the same KVStore instance.
type ArcTable struct {
	kv           kvstore.KVStore
	bloomManager *arctable.BloomFilterManager // Uses common BloomFilterManager
}

var _ arctable.MaterializedRootIndex = (*ArcTable)(nil)

// NewArcTable creates a new ArcTable with the given KVStore and optional configuration.
// Bloom filter is disabled by default; use WithBloomCache to enable it.
//
// Example usage:
//
//	// Simple: use defaults
//	arctable, _ := overwrite.NewArcTable(overwrite.WithKVStore(kv))
//
//	// With bloom cache
//	arctable, _ := overwrite.NewArcTable(
//	    overwrite.WithKVStore(kv),
//	    overwrite.WithBloomCache(bloomCache),
//	)
func NewArcTable(opts ...Option) (*ArcTable, error) {
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}

	if o.kv == nil {
		return nil, fmt.Errorf("KVStore is required")
	}

	bloomManager := arctable.NewBloomFilterManager(o.bloomCache)

	return &ArcTable{
		kv:           o.kv,
		bloomManager: bloomManager,
	}, nil
}

// CreateNamespace creates a new namespace with custom bloom configuration.
func (e *ArcTable) CreateNamespace(ctx context.Context, namespace string, cfg *bloom.NamespaceConfig) error {
	return e.bloomManager.CreateNamespace(ctx, namespace, cfg)
}

// MightContain checks if a path might exist in the namespace using bloom filter.
// Returns false if the path definitely doesn't exist (can skip KVStore lookup).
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

// Get retrieves the target CID for a path within a namespace.
// First checks bloom filter, then queries KVStore.
func (e *ArcTable) Get(ctx context.Context, namespace string, root cid.Cid, path arcset.Path) (cid.Cid, error) {
	// Quick bloom filter check
	if !e.MightContain(ctx, namespace, path) {
		arctable.ObserveLookupTermination(ctx, path, root, 0, arctable.LookupBloomMiss)
		return cid.Cid{}, arcset.ErrNotFound
	}

	valid, err := e.validateRoot(ctx, namespace, root)
	if err != nil {
		return cid.Cid{}, err
	}
	if !valid {
		arctable.ObserveLookupTermination(ctx, path, root, 0, arctable.LookupMiss)
		return cid.Cid{}, arcset.ErrNotFound
	}

	// Get the arc
	arctable.ObserveLookupVersion(ctx, root, []arcset.Path{path})
	arcKeyBytes := arctable.DefaultArcKey(namespace, path)
	val, err := e.kv.Get(ctx, arcKeyBytes)
	if err != nil {
		if err == kvstore.ErrNotFound {
			arctable.ObserveLookupTermination(ctx, path, root, 0, arctable.LookupMiss)
			return cid.Cid{}, arcset.ErrNotFound
		}
		return cid.Cid{}, fmt.Errorf("failed to get arc: %w", err)
	}

	target, err := cid.Cast(val)
	if err == nil {
		arctable.ObserveLookupTermination(ctx, path, root, 0, arctable.LookupHit)
	}
	return target, err
}

// BatchGet retrieves multiple target CIDs in a single operation.
// Uses bloom filter to filter out definitely-not-present paths.
func (e *ArcTable) BatchGet(ctx context.Context, namespace string, root cid.Cid, paths []arcset.Path) (map[arcset.Path]cid.Cid, error) {
	// Filter paths using bloom filter
	mightExist := e.MightContainBatch(ctx, namespace, paths)
	filteredPaths := make([]arcset.Path, 0, len(paths))
	for _, p := range paths {
		if mightExist[p] {
			filteredPaths = append(filteredPaths, p)
		} else {
			arctable.ObserveLookupTermination(ctx, p, root, 0, arctable.LookupBloomMiss)
		}
	}

	if len(filteredPaths) == 0 {
		return map[arcset.Path]cid.Cid{}, nil
	}

	valid, err := e.validateRoot(ctx, namespace, root)
	if err != nil {
		return nil, err
	}
	if !valid {
		for _, path := range filteredPaths {
			arctable.ObserveLookupTermination(ctx, path, root, 0, arctable.LookupMiss)
		}
		return nil, arcset.ErrNotFound
	}

	// Build keys for batch get
	sort.Slice(filteredPaths, func(i, j int) bool { return filteredPaths[i].String() < filteredPaths[j].String() })
	arctable.ObserveLookupVersion(ctx, root, filteredPaths)
	keys := make([][]byte, len(filteredPaths))
	pathToKey := make(map[string]arcset.Path, len(filteredPaths))
	for i, path := range filteredPaths {
		key := arctable.DefaultArcKey(namespace, path)
		keys[i] = key
		pathToKey[string(key)] = path
	}

	// Use KVStore BatchGet for efficient bulk retrieval
	kvResults, err := e.kv.BatchGet(ctx, keys)
	if err != nil {
		return nil, fmt.Errorf("failed to batch get arcs: %w", err)
	}

	// Convert results to CID map
	results := make(map[arcset.Path]cid.Cid)
	for _, key := range keys {
		keyStr := string(key)
		path := pathToKey[keyStr]
		val, ok := kvResults[keyStr]
		if !ok {
			arctable.ObserveLookupTermination(ctx, path, root, 0, arctable.LookupMiss)
			continue
		}
		if c, err := cid.Cast(val); err == nil {
			results[path] = c
			arctable.ObserveLookupTermination(ctx, path, root, 0, arctable.LookupHit)
		}
	}

	return results, nil
}

// Update stores arc entries with a new commitment root.
// Updates the namespace bloom filter incrementally.
func (e *ArcTable) Update(ctx context.Context, namespace string, newRoot, oldRoot cid.Cid, arcs arcset.ArcSet) error {
	arcMap, err := arcset.ToPathMap(arcs)
	if err != nil {
		return err
	}
	batch := e.kv.Batch()

	// Store exactly one current root per namespace. Replacing this value
	// invalidates oldRoot without creating a global root-to-namespace collision.
	// A rootless (undef/undef) update persists internal arcs without changing
	// the current root; an undefined new root with a defined old root retires it.
	currentRootKey := arctable.OverwriteCurrentRootKey(namespace)
	if newRoot != cid.Undef {
		if err := batch.Put(currentRootKey, newRoot.Bytes()); err != nil {
			batch.Cancel()
			return fmt.Errorf("failed to set namespace current root: %w", err)
		}
	} else if oldRoot != cid.Undef {
		if err := batch.Delete(currentRootKey); err != nil {
			batch.Cancel()
			return fmt.Errorf("failed to clear namespace current root: %w", err)
		}
	}

	// Track added paths for bloom filter update
	var addedPaths []string

	// Add/Update/Delete arcs in canonical order so the overwrite diagnostic
	// remains reproducible down to backend batch write order.
	for _, path := range sortedArcPaths(arcMap) {
		target := arcMap[path]
		key := arctable.DefaultArcKey(namespace, path)
		if target == cid.Undef {
			// Delete the arc
			if err := batch.Delete(key); err != nil {
				batch.Cancel()
				return fmt.Errorf("failed to delete arc %s: %w", path.String(), err)
			}
		} else {
			addedPaths = append(addedPaths, path.String())
			// Add/Update the arc
			val := target.Bytes()
			if err := batch.Put(key, val); err != nil {
				batch.Cancel()
				return fmt.Errorf("failed to put arc %s: %w", path.String(), err)
			}
		}
	}

	// Persist Bloom additions first. If the ArcTable batch later fails, the
	// Bloom filter can only contain safe false positives; the inverse ordering
	// could leave a persisted arc hidden by a false negative after restart.
	if e.bloomManager.Enabled() && len(addedPaths) > 0 {
		if err := e.bloomManager.AddBatch(ctx, namespace, addedPaths); err != nil {
			batch.Cancel()
			return fmt.Errorf("failed to update namespace bloom filter: %w", err)
		}
	}

	if err := batch.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit update: %w", err)
	}

	return nil
}

func sortedArcPaths(arcs map[arcset.Path]cid.Cid) []arcset.Path {
	paths := make([]arcset.Path, 0, len(arcs))
	for path := range arcs {
		paths = append(paths, path)
	}
	sort.Slice(paths, func(i, j int) bool { return paths[i].String() < paths[j].String() })
	return paths
}

// Snapshot returns an immutable snapshot of all arcs in the namespace.
func (e *ArcTable) Snapshot(ctx context.Context, namespace string, root cid.Cid) (arcset.ArcSet, error) {
	return e.snapshot(ctx, namespace, root)
}

// SnapshotWithWorkBudget returns an immutable snapshot while charging every
// physical KV read to budget.
func (e *ArcTable) SnapshotWithWorkBudget(ctx context.Context, namespace string, root cid.Cid, budget arctable.WorkBudget) (arcset.ArcSet, error) {
	if budget == nil {
		return nil, fmt.Errorf("snapshot work budget is nil")
	}
	return e.snapshot(kvstore.WithReadWorkBudget(ctx, budget), namespace, root)
}

func (e *ArcTable) snapshot(ctx context.Context, namespace string, root cid.Cid) (arcset.ArcSet, error) {
	valid, err := e.validateRoot(ctx, namespace, root)
	if err != nil {
		return nil, err
	}
	if !valid {
		return arcset.NewSet(), nil
	}

	// Load all arcs into memory
	arcs := make(map[string]cid.Cid)
	prefix := arctable.DefaultNamespacePrefix(namespace)
	iter := e.kv.NewIterator(ctx, prefix, kvstore.PrefixEnd(prefix))
	defer iter.Close()

	for iter.Next() {
		key := iter.Key()
		if !bytes.HasPrefix(key, prefix) {
			return nil, fmt.Errorf("%w: key %x does not have ArcTable prefix %x", kvstore.ErrIteratorOutOfRange, key, prefix)
		}
		path := string(key[len(prefix):])
		val := iter.Value()
		if c, err := cid.Cast(val); err == nil {
			arcs[path] = c
		}
	}

	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("iterator error: %w", err)
	}

	snapshot, err := arcset.NewArcSet(arcs)
	if err != nil {
		return nil, err
	}
	return snapshot, nil
}

// Iterate returns a streaming iterator over all arcs in the namespace.
func (e *ArcTable) Iterate(ctx context.Context, namespace string, root cid.Cid) arcset.Iterator {
	valid, err := e.validateRoot(ctx, namespace, root)
	if err != nil {
		return &emptyIterator{err: err}
	}
	if !valid {
		return &emptyIterator{}
	}

	prefix := arctable.DefaultNamespacePrefix(namespace)
	iter := e.kv.NewIterator(ctx, prefix, kvstore.PrefixEnd(prefix))

	return &arcTableIterator{
		iter:   iter,
		prefix: prefix,
	}
}

func (e *ArcTable) validateRoot(ctx context.Context, namespace string, root cid.Cid) (bool, error) {
	if root == cid.Undef {
		return true, nil
	}

	value, err := e.kv.Get(ctx, arctable.OverwriteCurrentRootKey(namespace))
	if errors.Is(err, kvstore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to resolve namespace current root: %w", err)
	}
	currentRoot, err := cid.Cast(value)
	if err != nil {
		return false, fmt.Errorf("invalid namespace current root: %w", err)
	}
	return currentRoot.Equals(root), nil
}

// HasMaterializedRoot checks the overwrite backend's durable current-root
// marker without scanning the namespace ArcSet.
func (e *ArcTable) HasMaterializedRoot(ctx context.Context, namespace string, root cid.Cid) (bool, error) {
	if !root.Defined() {
		return false, nil
	}
	return e.validateRoot(ctx, namespace, root)
}

// Close releases resources.
func (e *ArcTable) Close() error {
	if bc := e.bloomManager.GetBloomCache(); bc != nil {
		bc.Clear()
	}
	return nil
}

// Stats returns bloom filter cache statistics.
func (e *ArcTable) Stats() map[string]any {
	if !e.bloomManager.Enabled() {
		return map[string]any{
			"bloom_enabled": false,
		}
	}
	return map[string]any{
		"bloom_enabled": true,
		"cache_size":    e.bloomManager.GetBloomCache().Size(),
	}
}

// arcTableIterator implements arcset.Iterator for the ArcTable.
type arcTableIterator struct {
	iter   kvstore.Iterator
	prefix []byte
	err    error
}

func (it *arcTableIterator) Next() (arcset.Path, cid.Cid, bool) {
	if it.err != nil {
		return "", cid.Cid{}, false
	}
	for {
		if !it.iter.Next() {
			return "", cid.Cid{}, false
		}

		key := it.iter.Key()
		if !bytes.HasPrefix(key, it.prefix) {
			it.err = fmt.Errorf("%w: key %x does not have ArcTable prefix %x", kvstore.ErrIteratorOutOfRange, key, it.prefix)
			return "", cid.Cid{}, false
		}
		path := arcset.CanonicalizePath(string(key[len(it.prefix):]))

		val := it.iter.Value()
		c, err := cid.Cast(val)
		if err != nil {
			continue // Skip invalid entries
		}

		return path, c, true
	}
}

func (it *arcTableIterator) Err() error {
	if it.err != nil {
		return it.err
	}
	return it.iter.Err()
}

func (it *arcTableIterator) Close() {
	it.iter.Close()
}

// emptyIterator is an empty iterator for invalid root cases or a sticky error
// iterator when streaming iteration cannot be initialized.
type emptyIterator struct {
	err error
}

func (it *emptyIterator) Next() (arcset.Path, cid.Cid, bool) {
	return "", cid.Cid{}, false
}

func (it *emptyIterator) Err() error {
	return it.err
}

func (it *emptyIterator) Close() {}
