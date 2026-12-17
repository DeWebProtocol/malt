// Package fs provides filesystem-backed KV stores with immutable value
// objects. The snapshot mode atomically replaces a complete index; the
// generational mode publishes incremental primary index generations and HEAD.
package fs

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/dewebprotocol/malt-client/storage/kv"
)

// GenerationalMode selects incremental durable generations with a bounded index.
const GenerationalMode = "incremental-generations-bounded-index/v2"

const (
	indexFile          = "INDEX.json"
	headFile           = "HEAD.json"
	objectsDir         = "objects"
	generationsDir     = "generations"
	indexMode          = 0o644
	objectMode         = 0o644
	generationMode     = 0o644
	generationWidth    = 20
	directoryReadBatch = 256
)

var (
	errClosed                       = errors.New("filesystem KV is closed")
	errGenerationalRecoveryRequired = errors.New("generational FSKV requires reopen after an auxiliary-index failure")
)

type diskIndex struct {
	Version int               `json:"version"`
	Objects map[string]string `json:"objects"`
}

type diskHead struct {
	Version    int    `json:"version"`
	Generation uint64 `json:"generation"`
}

type generationOperation struct {
	Key    string `json:"key"`
	Object string `json:"object,omitempty"`
	Delete bool   `json:"delete,omitempty"`
}

type diskGeneration struct {
	Version    int                   `json:"version"`
	Generation uint64                `json:"generation"`
	Operations []generationOperation `json:"operations"`
}

type persistenceMode uint8

const (
	atomicSnapshotMode persistenceMode = iota
	incrementalGenerationMode
)

// KV is a filesystem-backed implementation of kvstore.KVStore.
type KV struct {
	rootFS            *os.Root
	objectsFS         *os.Root
	generationsFS     *os.Root
	mu                sync.RWMutex
	index             map[string]string // hex key -> root-relative immutable object path
	generationalIndex *generationalDiskIndex
	generation        uint64
	mode              persistenceMode
	recoveryRequired  bool
	pendingSync       atomic.Bool // a visible index/HEAD rename still needs a directory sync
	rootLock          rootLock
	syncDirectory     func(*os.Root) error
	writeObserver     WriteObserver
	closed            bool
	closeOnce         sync.Once
	closeErr          error
}

// New opens or creates a filesystem KV store using its atomic index.
func New(root string) (*KV, error) {
	return newWithMode(root, syncDirectory, atomicSnapshotMode)
}

// NewGenerational opens an incremental-generation filesystem KV. Each commit publishes only its changed keys plus one atomic HEAD
// pointer. The generation chain is the primary index history, not a duplicate
// WAL, and no checkpoint or compaction is performed automatically. A bounded,
// process-temporary disk index is rebuilt from that chain and is never stored
// in the primary directory.
func NewGenerational(root string) (*KV, error) {
	return newWithMode(root, syncDirectory, incrementalGenerationMode)
}

func newWithDirectorySync(root string, syncFn func(*os.Root) error) (*KV, error) {
	return newWithMode(root, syncFn, atomicSnapshotMode)
}

func newWithMode(root string, syncFn func(*os.Root) error, mode persistenceMode) (*KV, error) {
	return newWithModeAndObserver(root, syncFn, mode, nil)
}

func newWithModeAndObserver(root string, syncFn func(*os.Root) error, mode persistenceMode, observer WriteObserver) (*KV, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	lock, err := acquireRootLock(rootFS)
	if err != nil {
		return nil, errors.Join(err, rootFS.Close())
	}
	store := &KV{rootFS: rootFS, rootLock: lock, syncDirectory: syncFn, mode: mode, writeObserver: observer}
	closeOnError := func(err error) (*KV, error) {
		// Recovery errors must not trigger orphan reclamation against a partial
		// or untrusted in-memory index. Close descriptors without cleanup.
		store.mu.Lock()
		store.closed = true
		store.mu.Unlock()
		return nil, errors.Join(err, store.Close())
	}
	if err := ensureObjectsDirectory(rootFS); err != nil {
		return closeOnError(err)
	}
	objectsFS, err := rootFS.OpenRoot(objectsDir)
	if err != nil {
		return closeOnError(err)
	}
	store.objectsFS = objectsFS
	if mode == incrementalGenerationMode {
		if err := ensureRealDirectory(rootFS, generationsDir); err != nil {
			return closeOnError(err)
		}
		generationsFS, err := rootFS.OpenRoot(generationsDir)
		if err != nil {
			return closeOnError(err)
		}
		store.generationsFS = generationsFS
		generationalIndex, err := openGenerationalDiskIndex()
		if err != nil {
			return closeOnError(fmt.Errorf("open bounded generational FSKV index: %w", err))
		}
		store.generationalIndex = generationalIndex
		generation, err := store.loadGenerationIndex()
		if err != nil {
			return closeOnError(err)
		}
		store.generation = generation
		if err := store.cleanupGenerationalState(generation); err != nil {
			return closeOnError(fmt.Errorf("strict generational FSKV recovery: %w", err))
		}
		return store, nil
	}
	index, err := store.loadIndex()
	if err != nil {
		return closeOnError(err)
	}
	store.index = index
	// A prior crash may leave both an unsynced replacement index and objects
	// referenced by the preceding durable index. Make the currently visible
	// index directory entry durable before treating it as authoritative for
	// reclamation. If that sync fails, retaining both generations is safest.
	if err := store.syncDirectory(rootFS); err == nil {
		_ = store.cleanupOrphanObjects(index)
	} else {
		store.pendingSync.Store(true)
	}
	return store, nil
}

func ensureObjectsDirectory(root *os.Root) error {
	info, err := root.Lstat(objectsDir)
	if os.IsNotExist(err) {
		if err := root.Mkdir(objectsDir, 0o755); err != nil && !os.IsExist(err) {
			return err
		}
		// Re-read after creation so a concurrent replacement cannot make a
		// symlink acceptable merely because this process created the path.
		info, err = root.Lstat(objectsDir)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("filesystem KV objects path %q must be a real directory", objectsDir)
	}
	return nil
}

func ensureRealDirectory(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if os.IsNotExist(err) {
		if err := root.Mkdir(name, 0o755); err != nil && !os.IsExist(err) {
			return err
		}
		info, err = root.Lstat(name)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("filesystem KV path %q must be a real directory", name)
	}
	return nil
}

func (k *KV) loadGenerationIndex() (uint64, error) {
	raw, err := k.rootFS.ReadFile(headFile)
	if os.IsNotExist(err) {
		if err := requireEmptyForInitialization(headFile, k.objectsFS, k.generationsFS); err != nil {
			return 0, err
		}
		if _, err := k.publishHead(0); err != nil {
			return 0, err
		}
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var head diskHead
	if err := json.Unmarshal(raw, &head); err != nil {
		return 0, fmt.Errorf("decode generational FSKV head: %w", err)
	}
	if head.Version != 1 || head.Generation >= 1<<63 {
		return 0, errors.New("generational FSKV head has unsupported format")
	}
	for generation := uint64(1); generation <= head.Generation; generation++ {
		value, err := k.generationsFS.ReadFile(generationFileName(generation))
		if err != nil {
			return 0, fmt.Errorf("read generational FSKV generation %d: %w", generation, err)
		}
		var record diskGeneration
		if err := json.Unmarshal(value, &record); err != nil {
			return 0, fmt.Errorf("decode generational FSKV generation %d: %w", generation, err)
		}
		if err := validateGeneration(record, generation); err != nil {
			return 0, err
		}
		if err := k.generationalIndex.apply(record.Operations); err != nil {
			return 0, fmt.Errorf("rebuild bounded generational FSKV index at generation %d: %w", generation, err)
		}
	}
	return head.Generation, nil
}

func validateGeneration(record diskGeneration, want uint64) error {
	if record.Version != 1 || record.Generation != want || len(record.Operations) == 0 {
		return fmt.Errorf("generational FSKV generation %d has unsupported format", want)
	}
	seen := make(map[string]struct{}, len(record.Operations))
	for _, operation := range record.Operations {
		decoded, err := hex.DecodeString(operation.Key)
		if err != nil || operation.Key != hex.EncodeToString(decoded) {
			return fmt.Errorf("generational FSKV generation %d contains an invalid key", want)
		}
		if _, ok := seen[operation.Key]; ok {
			return fmt.Errorf("generational FSKV generation %d repeats a key", want)
		}
		seen[operation.Key] = struct{}{}
		if operation.Delete == (operation.Object != "") || (!operation.Delete && !safeObjectPath(operation.Object)) {
			return fmt.Errorf("generational FSKV generation %d contains an invalid operation", want)
		}
	}
	return nil
}

func applyGeneration(index map[string]string, operations []generationOperation) {
	for _, operation := range operations {
		if operation.Delete {
			delete(index, operation.Key)
		} else {
			index[operation.Key] = operation.Object
		}
	}
}

func generationFileName(generation uint64) string {
	return fmt.Sprintf("%0*d.json", generationWidth, generation)
}

func parseGenerationFileName(name string) (uint64, bool) {
	if len(name) != generationWidth+len(".json") || !strings.HasSuffix(name, ".json") {
		return 0, false
	}
	value, err := strconv.ParseUint(strings.TrimSuffix(name, ".json"), 10, 64)
	return value, err == nil && value > 0
}

func (k *KV) publishHead(generation uint64) (bool, error) {
	raw, err := json.Marshal(diskHead{Version: 1, Generation: generation})
	if err != nil {
		return false, err
	}
	return k.writeAtomic(k.rootFS, headFile, raw, indexMode)
}

func (k *KV) cleanupGenerationalState(generation uint64) error {
	// HEAD is the only authority selecting a generation chain. Its rename may
	// have become visible before the containing directory was durable. Confirm
	// that authority first; otherwise retain every generation and object so
	// either crash outcome remains recoverable.
	if err := k.syncDirectory(k.rootFS); err != nil {
		return fmt.Errorf("sync generational FSKV head before reclamation: %w", err)
	}
	if err := k.cleanupOrphanGenerations(generation); err != nil {
		return err
	}
	if err := k.cleanupGenerationalObjects(); err != nil {
		return err
	}
	if err := k.cleanupHeadTemps(); err != nil {
		return err
	}
	return errors.Join(k.syncDirectory(k.generationsFS), k.syncDirectory(k.objectsFS), k.syncDirectory(k.rootFS))
}

// cleanupGenerationalObjects validates the complete primary object namespace
// before reclaiming orphans. Publication recovery therefore cannot silently
// accept a missing/corrupt referenced object, a symlink, or an unexpected
// directory entry and later report a clean RQ3 snapshot.
func (k *KV) cleanupGenerationalObjects() error {
	if err := k.validateObjectsDirectory(); err != nil {
		return err
	}
	if k.generationalIndex == nil {
		return errors.New("generational FSKV bounded index is unavailable")
	}
	if err := k.generationalIndex.iterateReferences(func(name string) error {
		object := filepath.Join(objectsDir, name)
		if _, err := k.readObject(object); err != nil {
			return fmt.Errorf("validate referenced generational FSKV object %q: %w", object, err)
		}
		return nil
	}); err != nil {
		return err
	}
	return visitDirectoryEntries(k.objectsFS, func(entry os.DirEntry) error {
		name := entry.Name()
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !canonicalObjectName(name) || entry.Type()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("generational FSKV objects contains unexpected entry %q", name)
		}
		referenced, err := k.generationalIndex.references(name)
		if err != nil {
			return err
		}
		if referenced {
			return nil
		}
		if err := k.objectsFS.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	})
}

func (k *KV) cleanupOrphanGenerations(head uint64) error {
	if err := k.validateGenerationsDirectory(); err != nil {
		return err
	}
	return visitDirectoryEntries(k.generationsFS, func(entry os.DirEntry) error {
		name := entry.Name()
		sequence, valid := parseGenerationFileName(name)
		temporary := strings.HasPrefix(name, ".") && strings.Contains(name, ".tmp-")
		if !entry.Type().IsRegular() || (!temporary && !valid) {
			return fmt.Errorf("generational FSKV generations contains unexpected entry %q", name)
		}
		if temporary || sequence > head {
			if err := k.generationsFS.Remove(name); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	})
}

func visitDirectoryEntries(root *os.Root, visit func(os.DirEntry) error) (resultErr error) {
	directory, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, directory.Close())
	}()
	for {
		entries, readErr := directory.ReadDir(directoryReadBatch)
		for _, entry := range entries {
			if err := visit(entry); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func (k *KV) cleanupHeadTemps() error {
	dir, err := k.rootFS.Open(".")
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	err = errors.Join(err, dir.Close())
	if err != nil {
		return err
	}
	prefix := "." + headFile + ".tmp-"
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) && entry.Type().IsRegular() {
			if err := k.rootFS.Remove(entry.Name()); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

func (k *KV) loadIndex() (map[string]string, error) {
	raw, err := k.rootFS.ReadFile(indexFile)
	if err == nil {
		var value diskIndex
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, fmt.Errorf("decode filesystem KV index: %w", err)
		}
		if value.Version != 1 || value.Objects == nil {
			return nil, fmt.Errorf("filesystem KV index has unsupported format")
		}
		for encoded, object := range value.Objects {
			if _, err := hex.DecodeString(encoded); err != nil || !safeObjectPath(object) {
				return nil, fmt.Errorf("filesystem KV index contains an invalid entry")
			}
		}
		return value.Objects, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	if err := requireEmptyForInitialization(indexFile, k.objectsFS); err != nil {
		return nil, err
	}
	index := make(map[string]string)
	if _, err := k.publishIndex(index); err != nil {
		return nil, err
	}
	return index, nil
}

// The writer holds the store lock. Only a fresh store can acquire an empty
// index: without the original index, none of the remaining data is known to
// be reclaimable.
func requireEmptyForInitialization(index string, dirs ...*os.Root) error {
	for _, dir := range dirs {
		f, err := dir.Open(".")
		if err != nil {
			return err
		}
		names, err := f.Readdirnames(1)
		if errors.Is(err, io.EOF) {
			err = nil
		}
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		if len(names) != 0 {
			return fmt.Errorf("incomplete filesystem KV: missing %s with data in %s", index, dir.Name())
		}
	}
	return nil
}

func safeObjectPath(path string) bool {
	clean := filepath.Clean(path)
	if clean == "." || clean == ".." || filepath.IsAbs(clean) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return false
	}
	parts := strings.Split(filepath.ToSlash(clean), "/")
	if len(parts) != 2 {
		return false
	}
	return parts[0] == objectsDir && canonicalObjectName(parts[1])
}

func canonicalObjectName(name string) bool {
	if len(name) != sha256.Size*2 {
		return false
	}
	decoded, err := hex.DecodeString(name)
	return err == nil && name == hex.EncodeToString(decoded)
}

func (k *KV) lookupObjectLocked(key []byte) (string, bool, error) {
	if k.recoveryRequired {
		return "", false, errGenerationalRecoveryRequired
	}
	if k.mode == incrementalGenerationMode {
		return k.generationalIndex.lookup(key)
	}
	object, ok := k.index[hex.EncodeToString(key)]
	return object, ok, nil
}

func (k *KV) iterateIndexLocked(start, end []byte, visit func([]byte, string) error) error {
	if k.recoveryRequired {
		return errGenerationalRecoveryRequired
	}
	if k.mode == incrementalGenerationMode {
		return k.generationalIndex.iterate(start, end, visit)
	}
	for encoded, object := range k.index {
		key, err := hex.DecodeString(encoded)
		if err != nil {
			return err
		}
		if start != nil && compareKeys(key, start) < 0 || end != nil && compareKeys(key, end) >= 0 {
			continue
		}
		if err := visit(key, object); err != nil {
			return err
		}
	}
	return nil
}

func (k *KV) Get(ctx context.Context, key []byte) ([]byte, error) {
	if err := kvstore.SpendReadWork(ctx, 1); err != nil {
		return nil, err
	}
	k.mu.RLock()
	if k.closed {
		k.mu.RUnlock()
		return nil, errClosed
	}
	object, ok, err := k.lookupObjectLocked(key)
	if err != nil {
		k.mu.RUnlock()
		return nil, err
	}
	if !ok {
		k.mu.RUnlock()
		return nil, kvstore.ErrNotFound
	}
	data, err := k.readObject(object)
	k.mu.RUnlock()
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("filesystem KV object %q is missing: %w", object, err)
	}
	return data, err
}

func (k *KV) BatchGet(ctx context.Context, keys [][]byte) (map[string][]byte, error) {
	results := make(map[string][]byte, len(keys))
	k.mu.RLock()
	defer k.mu.RUnlock()
	if k.closed {
		return nil, errClosed
	}
	if k.recoveryRequired {
		return nil, errGenerationalRecoveryRequired
	}
	if k.mode == incrementalGenerationMode {
		for range keys {
			if err := kvstore.SpendReadWork(ctx, 1); err != nil {
				return nil, err
			}
		}
		objects, err := k.generationalIndex.lookupBatch(keys)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			object, ok := objects[string(key)]
			if !ok {
				continue
			}
			data, err := k.readObject(object)
			if err != nil {
				return nil, fmt.Errorf("read key %q: %w", key, err)
			}
			results[string(key)] = data
		}
		return results, nil
	}
	for _, key := range keys {
		if err := kvstore.SpendReadWork(ctx, 1); err != nil {
			return nil, err
		}
		object, ok, err := k.lookupObjectLocked(key)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		data, err := k.readObject(object)
		if err != nil {
			return nil, fmt.Errorf("read key %q: %w", key, err)
		}
		results[string(key)] = data
	}
	return results, nil
}

func (k *KV) Put(ctx context.Context, key, value []byte) error {
	batch := k.Batch()
	if err := batch.Put(key, value); err != nil {
		return err
	}
	return batch.Commit(ctx)
}

func (k *KV) Delete(ctx context.Context, key []byte) error {
	batch := k.Batch()
	if err := batch.Delete(key); err != nil {
		return err
	}
	return batch.Commit(ctx)
}

func (k *KV) Has(ctx context.Context, key []byte) (bool, error) {
	if err := kvstore.SpendReadWork(ctx, 1); err != nil {
		return false, err
	}
	k.mu.RLock()
	if k.closed {
		k.mu.RUnlock()
		return false, errClosed
	}
	_, ok, err := k.lookupObjectLocked(key)
	k.mu.RUnlock()
	return ok, err
}

func (k *KV) NewIterator(ctx context.Context, start, end []byte) kvstore.Iterator {
	k.mu.RLock()
	defer k.mu.RUnlock()
	if k.closed {
		return &fsIterator{ctx: ctx, index: -1, err: errClosed}
	}
	entries := make([]iteratorEntry, 0)
	err := k.iterateIndexLocked(start, end, func(key []byte, object string) error {
		if err := kvstore.SpendReadWork(ctx, 1); err != nil {
			return err
		}
		value, err := k.readObject(object)
		if err != nil {
			return err
		}
		entries = append(entries, iteratorEntry{key: key, value: value})
		return nil
	})
	if err != nil {
		return &fsIterator{ctx: ctx, index: -1, err: err}
	}
	sort.Slice(entries, func(i, j int) bool { return compareKeys(entries[i].key, entries[j].key) < 0 })
	return &fsIterator{ctx: ctx, entries: entries, index: -1}
}

func (k *KV) Batch() kvstore.Batch { return &fsBatch{kv: k} }

// ConfirmDurable makes the currently visible index/HEAD directory entry durable
// even after an earlier commit returned an uncertain-publication error.
func (k *KV) ConfirmDurable(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	if k.closed {
		return errClosed
	}
	if k.recoveryRequired {
		return errGenerationalRecoveryRequired
	}
	if !k.pendingSync.Load() {
		return nil
	}
	if err := k.syncDirectory(k.rootFS); err != nil {
		return err
	}
	k.pendingSync.Store(false)
	return nil
}

func (k *KV) Close() error {
	k.closeOnce.Do(func() {
		k.mu.Lock()
		var cleanupErr error
		if k.mode == incrementalGenerationMode && !k.closed && !k.recoveryRequired {
			cleanupErr = k.cleanupGenerationalState(k.generation)
		}
		k.closed = true
		lock := k.rootLock
		rootFS := k.rootFS
		objectsFS := k.objectsFS
		generationsFS := k.generationsFS
		generationalIndex := k.generationalIndex
		k.rootLock = nil
		k.rootFS = nil
		k.objectsFS = nil
		k.generationsFS = nil
		k.generationalIndex = nil
		k.mu.Unlock()
		var generationErr, objectErr, rootErr, lockErr, generationalIndexErr error
		if generationsFS != nil {
			generationErr = generationsFS.Close()
		}
		if objectsFS != nil {
			objectErr = objectsFS.Close()
		}
		if rootFS != nil {
			rootErr = rootFS.Close()
		}
		if lock != nil {
			lockErr = lock.Close()
		}
		if generationalIndex != nil {
			generationalIndexErr = generationalIndex.close()
		}
		k.closeErr = errors.Join(cleanupErr, generationErr, objectErr, rootErr, lockErr, generationalIndexErr)
	})
	return k.closeErr
}

func compareKeys(a, b []byte) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	default:
		return 0
	}
}

type iteratorEntry struct {
	key   []byte
	value []byte
}

type fsIterator struct {
	ctx     context.Context
	entries []iteratorEntry
	index   int
	err     error
}

func (it *fsIterator) Next() bool {
	if it.err != nil {
		return false
	}
	if err := it.ctx.Err(); err != nil {
		it.err = err
		return false
	}
	it.index++
	return it.index < len(it.entries)
}

func (it *fsIterator) Key() []byte {
	if it.index < 0 || it.index >= len(it.entries) {
		return nil
	}
	return append([]byte(nil), it.entries[it.index].key...)
}

func (it *fsIterator) Value() []byte {
	if it.index < 0 || it.index >= len(it.entries) {
		return nil
	}
	return append([]byte(nil), it.entries[it.index].value...)
}

func (it *fsIterator) Err() error { return it.err }
func (it *fsIterator) Close()     { it.entries = nil }

type batchOp struct {
	delete bool
	key    []byte
	value  []byte
}

type fsBatch struct {
	kv  *KV
	ops []batchOp
}

func (b *fsBatch) Put(key, value []byte) error {
	b.ops = append(b.ops, batchOp{key: append([]byte(nil), key...), value: append([]byte(nil), value...)})
	return nil
}

func (b *fsBatch) Delete(key []byte) error {
	b.ops = append(b.ops, batchOp{delete: true, key: append([]byte(nil), key...)})
	return nil
}

func (b *fsBatch) Commit(ctx context.Context) error {
	if b.kv == nil {
		return errors.New("filesystem KV batch is closed")
	}
	b.kv.mu.Lock()
	defer b.kv.mu.Unlock()
	if b.kv.closed {
		return errClosed
	}
	if b.kv.recoveryRequired {
		return errGenerationalRecoveryRequired
	}
	if err := b.kv.validateObjectsDirectory(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(b.ops) == 0 {
		b.Cancel()
		return nil
	}
	if b.kv.mode == incrementalGenerationMode {
		return b.commitGenerationalLocked(ctx)
	}
	next := make(map[string]string, len(b.kv.index)+len(b.ops))
	for key, object := range b.kv.index {
		next[key] = object
	}
	for _, op := range b.ops {
		if err := ctx.Err(); err != nil {
			return err
		}
		encoded := hex.EncodeToString(op.key)
		if op.delete {
			delete(next, encoded)
			continue
		}
		object, err := b.kv.writeObject(op.key, op.value)
		if err != nil {
			return err
		}
		next[encoded] = object
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.kv.validateObjectsDirectory(); err != nil {
		return err
	}
	published, err := b.kv.publishIndex(next)
	if published {
		b.kv.pendingSync.Store(err != nil)
		b.kv.index = next
	}
	if err != nil {
		if published {
			b.Cancel()
			return fmt.Errorf("filesystem KV index was published but directory sync failed; durability is uncertain: %w", err)
		}
		return err
	}
	// Reclaim only after the new index and its directory entry are durable. If
	// directory sync fails, retaining objects from both index generations keeps
	// either crash outcome readable; the next successful open cleans them up.
	_ = b.kv.cleanupOrphanObjects(next)
	b.Cancel()
	return nil
}

func (b *fsBatch) commitGenerationalLocked(ctx context.Context) error {
	if err := b.kv.validateGenerationsDirectory(); err != nil {
		return err
	}
	if b.kv.generation == ^uint64(0) {
		return errors.New("generational FSKV generation exhausted")
	}
	coalesced := make(map[string]batchOp, len(b.ops))
	for _, operation := range b.ops {
		coalesced[hex.EncodeToString(operation.key)] = operation
	}
	keys := make([]string, 0, len(coalesced))
	for key := range coalesced {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	operations := make([]generationOperation, 0, len(keys))
	for _, encoded := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		operation := coalesced[encoded]
		if operation.delete {
			operations = append(operations, generationOperation{Key: encoded, Delete: true})
			continue
		}
		object, err := b.kv.writeObject(operation.key, operation.value)
		if err != nil {
			return err
		}
		operations = append(operations, generationOperation{Key: encoded, Object: object})
	}
	next := b.kv.generation + 1
	record, err := json.Marshal(diskGeneration{Version: 1, Generation: next, Operations: operations})
	if err != nil {
		return err
	}
	if _, err := b.kv.writeAtomic(b.kv.generationsFS, generationFileName(next), record, generationMode); err != nil {
		return fmt.Errorf("publish generational FSKV generation %d: %w", next, err)
	}
	published, err := b.kv.publishHead(next)
	if published {
		b.kv.pendingSync.Store(err != nil)
		b.kv.generation = next
		if indexErr := b.kv.generationalIndex.apply(operations); indexErr != nil {
			b.kv.recoveryRequired = true
			b.Cancel()
			return fmt.Errorf("generational FSKV head was published but bounded index update failed; reopen is required: %w", indexErr)
		}
	}
	if err != nil {
		if published {
			b.Cancel()
			return fmt.Errorf("generational FSKV head was published but directory sync failed; durability is uncertain: %w", err)
		}
		return err
	}
	b.Cancel()
	return nil
}

func (b *fsBatch) Cancel() {
	b.ops = nil
	b.kv = nil
}

func (k *KV) writeObject(_ []byte, value []byte) (string, error) {
	if err := k.validateObjectsDirectory(); err != nil {
		return "", err
	}
	digest := sha256.Sum256(value)
	name := hex.EncodeToString(digest[:])
	relative := filepath.Join(objectsDir, name)
	if info, err := k.objectsFS.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("filesystem KV object %q is not a regular file", relative)
		}
		existing, err := k.objectsFS.ReadFile(name)
		if err != nil {
			return "", err
		}
		if !bytes.Equal(existing, value) {
			return "", fmt.Errorf("filesystem KV object %q failed content validation", relative)
		}
		// The file may be left by a prior attempt whose rename succeeded but
		// objects/ directory sync failed. Confirm the directory entry is durable
		// before an index is allowed to reference the existing object.
		syncErr := k.syncDirectory(k.objectsFS)
		if k.writeObserver != nil {
			k.writeObserver(RecordWrite{Class: ObjectRecord, Path: filepath.ToSlash(relative), SHA256: name, SerializedBytes: uint64(len(value)), Reused: true, Published: true, DirectorySynced: syncErr == nil, Err: syncErr})
		}
		if syncErr != nil {
			return "", fmt.Errorf("sync existing filesystem KV object %q: %w", relative, syncErr)
		}
		return relative, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if _, err := k.writeAtomic(k.objectsFS, name, value, objectMode); err != nil {
		return "", err
	}
	return relative, nil
}

func (k *KV) publishIndex(index map[string]string) (bool, error) {
	raw, err := json.Marshal(diskIndex{Version: 1, Objects: index})
	if err != nil {
		return false, err
	}
	return k.writeAtomic(k.rootFS, indexFile, raw, indexMode)
}

func (k *KV) cleanupOrphanObjects(index map[string]string) error {
	if err := k.validateObjectsDirectory(); err != nil {
		return err
	}
	referenced := make(map[string]struct{}, len(index))
	for _, object := range index {
		referenced[filepath.Clean(object)] = struct{}{}
	}
	dir, err := k.objectsFS.Open(".")
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	closeErr := dir.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		relative := filepath.Join(objectsDir, entry.Name())
		if _, ok := referenced[relative]; ok {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := k.objectsFS.Remove(entry.Name()); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (k *KV) validateGenerationsDirectory() error {
	if k.generationsFS == nil {
		return errors.New("generational FSKV generations directory is not open")
	}
	current, err := k.rootFS.Lstat(generationsDir)
	if err != nil {
		return fmt.Errorf("validate generational FSKV generations path: %w", err)
	}
	original, err := k.generationsFS.Stat(".")
	if err != nil {
		return fmt.Errorf("validate open generational FSKV generations directory: %w", err)
	}
	if current.Mode()&os.ModeSymlink != 0 || !current.IsDir() || !os.SameFile(current, original) {
		return errors.New("generational FSKV generations directory was replaced while the store was open")
	}
	return nil
}

func (k *KV) validateObjectsDirectory() error {
	current, err := k.rootFS.Lstat(objectsDir)
	if err != nil {
		return fmt.Errorf("validate filesystem KV objects path: %w", err)
	}
	original, err := k.objectsFS.Stat(".")
	if err != nil {
		return fmt.Errorf("validate open filesystem KV objects directory: %w", err)
	}
	if current.Mode()&os.ModeSymlink != 0 || !current.IsDir() || !os.SameFile(current, original) {
		return fmt.Errorf("filesystem KV objects directory was replaced while the store was open")
	}
	return nil
}

func (k *KV) readObject(relative string) ([]byte, error) {
	if err := k.validateObjectsDirectory(); err != nil {
		return nil, err
	}
	name := filepath.Base(relative)
	info, err := k.objectsFS.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("filesystem KV object %q is not a regular file", relative)
	}
	data, err := k.objectsFS.ReadFile(name)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != name {
		return nil, fmt.Errorf("filesystem KV object %q failed digest validation", relative)
	}
	return data, nil
}

func (k *KV) writeAtomic(root *os.Root, name string, data []byte, mode os.FileMode) (published bool, resultErr error) {
	var record RecordWrite
	if k.writeObserver != nil {
		record = k.describeWrite(root, name, data)
		defer func() {
			record.Published = published
			record.Err = resultErr
			k.writeObserver(record)
		}()
	}
	file, tmp, err := createTemp(root, "."+filepath.Base(name)+".tmp-")
	if err != nil {
		return false, err
	}
	remove := true
	defer func() {
		_ = file.Close()
		if remove {
			_ = root.Remove(tmp)
		}
	}()
	if err := file.Chmod(mode); err != nil {
		return false, err
	}
	written, err := file.Write(data)
	record.WrittenBytes = uint64(written)
	if err != nil {
		return false, err
	}
	if written != len(data) {
		return false, io.ErrShortWrite
	}
	if err := file.Sync(); err != nil {
		return false, err
	}
	record.FileSynced = true
	if err := file.Close(); err != nil {
		return false, err
	}
	if err := root.Rename(tmp, name); err != nil {
		return false, err
	}
	remove = false
	if err := k.syncDirectory(root); err != nil {
		return true, err
	}
	record.DirectorySynced = true
	return true, nil
}

func createTemp(root *os.Root, prefix string) (*os.File, string, error) {
	for range 100 {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, "", err
		}
		name := prefix + hex.EncodeToString(random[:])
		file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if os.IsExist(err) {
			continue
		}
		return file, name, err
	}
	return nil, "", fmt.Errorf("create filesystem KV temporary file: exhausted unique names")
}

func syncDirectory(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

var _ kvstore.KVStore = (*KV)(nil)
