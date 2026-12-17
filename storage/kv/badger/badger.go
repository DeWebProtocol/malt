// Package badger provides a BadgerDB implementation of kvstore.KVStore.
package badger

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dgraph-io/badger/v4"
)

// KV is a BadgerDB implementation of kvstore.KVStore.
type KV struct {
	opts *options
	db   *badger.DB
	// A large batch spans physical transactions. Block new read snapshots and
	// other writers until it commits or its before-images have been restored.
	mu             sync.RWMutex
	closed         bool
	failure        error
	readers        atomic.Int64
	largeKeys      map[string]bool // protected by mu
	collectPending atomic.Bool
	// Fault injection at durable chunk boundaries; nil in production.
	afterChunk   func(int) error
	afterPublish func()
	afterRetire  func()
}

// New creates a new BadgerDB-backed KV store with the given options.
func New(opts ...Option) (*KV, error) {
	options := defaultOptions()
	for _, opt := range opts {
		opt(options)
	}

	badgerOpts := badger.DefaultOptions(options.path)
	if options.compact {
		// Badger allocates a skiplist arena from the memtable budget on open.
		// Badger maps twice the segment size per open disk database.
		badgerOpts.MemTableSize = 1 << 20
		badgerOpts.NumMemtables = 2
		badgerOpts.ValueThreshold = 32 << 10
		badgerOpts.BlockCacheSize = 2 << 20
		badgerOpts.IndexCacheSize = 1 << 20
		if !options.inMemory {
			badgerOpts.ValueLogFileSize = scopedValueLogSize
		}
	}
	badgerOpts.Logger = nil // Disable Badger logging
	// A successful KVStore batch is a durable boundary, not merely an atomic
	// visibility boundary. Client-root receipts and other callers may only be
	// returned after Badger has synchronously persisted the transaction.
	badgerOpts.SyncWrites = true
	if options.inMemory {
		badgerOpts.InMemory = true
		badgerOpts.Dir = ""      // Required for in-memory mode
		badgerOpts.ValueDir = "" // Required for in-memory mode
	}

	db, err := badger.Open(badgerOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to open BadgerDB: %w", err)
	}

	store := &KV{opts: options, db: db}
	if err := store.recoverBatch(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("recover Badger batch: %w", err)
	}
	if !options.inMemory {
		if err := store.collectLargeValues(); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("recover large Badger values: %w", err)
		}
	}
	return store, nil
}

func (b *KV) available(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.closed {
		return badger.ErrDBClosed
	}
	return b.failure
}

// Get retrieves a value by key.
func (b *KV) Get(ctx context.Context, key []byte) ([]byte, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if err := b.available(ctx); err != nil {
		return nil, err
	}
	if err := kvstore.SpendReadWork(ctx, 1); err != nil {
		return nil, err
	}
	var result []byte
	err := b.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get(key)
		if err != nil {
			return err
		}
		result, err = b.readValue(item)
		return err
	})
	if err != nil {
		if err == badger.ErrKeyNotFound {
			return nil, kvstore.ErrNotFound
		}
		return nil, err
	}
	return result, nil
}

// BatchGet retrieves multiple values by keys.
// Uses a single transaction with sorted keys for efficient sequential IO.
func (b *KV) BatchGet(ctx context.Context, keys [][]byte) (map[string][]byte, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if err := b.available(ctx); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return map[string][]byte{}, nil
	}

	// Sort keys for sequential traversal (better IO performance on LSM-tree)
	sortedKeys := make([][]byte, len(keys))
	copy(sortedKeys, keys)
	sort.Slice(sortedKeys, func(i, j int) bool {
		return string(sortedKeys[i]) < string(sortedKeys[j])
	})

	results := make(map[string][]byte)
	err := b.db.View(func(txn *badger.Txn) error {
		for _, key := range sortedKeys {
			if err := kvstore.SpendReadWork(ctx, 1); err != nil {
				return err
			}
			item, err := txn.Get(key)
			if err != nil {
				if err == badger.ErrKeyNotFound {
					continue // Skip not found keys
				}
				return err
			}
			val, err := b.readValue(item)
			if err != nil {
				return err
			}
			results[string(key)] = val
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return results, nil
}

// Put stores a key-value pair.
func (b *KV) Put(ctx context.Context, key, value []byte) error {
	return b.commitBatch(ctx, []badgerBatchOp{{key: key, value: value}})
}

// Delete removes a key.
func (b *KV) Delete(ctx context.Context, key []byte) error {
	return b.commitBatch(ctx, []badgerBatchOp{{key: key, delete: true}})
}

// Has checks if a key exists.
func (b *KV) Has(ctx context.Context, key []byte) (bool, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if err := b.available(ctx); err != nil {
		return false, err
	}
	if err := kvstore.SpendReadWork(ctx, 1); err != nil {
		return false, err
	}
	err := b.db.View(func(txn *badger.Txn) error {
		_, err := txn.Get(key)
		return err
	})
	if err != nil {
		if err == badger.ErrKeyNotFound {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// NewIterator creates an iterator over keys.
func (b *KV) NewIterator(ctx context.Context, start, end []byte) kvstore.Iterator {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if err := b.available(ctx); err != nil {
		return &badgerIterator{ctx: ctx, err: err}
	}
	txn := b.db.NewTransaction(false)
	opts := badger.DefaultIteratorOptions
	it := txn.NewIterator(opts)
	b.readers.Add(1)

	return &badgerIterator{
		owner:  b,
		ctx:    ctx,
		txn:    txn,
		it:     it,
		start:  append([]byte(nil), start...),
		end:    append([]byte(nil), end...),
		endSet: end != nil,
		init:   false,
	}
}

// Batch returns a batch writer.
func (b *KV) Batch() kvstore.Batch {
	return &badgerBatch{owner: b}
}

// Close releases resources.
func (b *KV) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true
	return b.db.Close()
}

// badgerIterator implements kvstore.Iterator.
type badgerIterator struct {
	owner  *KV
	ctx    context.Context
	txn    *badger.Txn
	it     *badger.Iterator
	start  []byte
	end    []byte
	endSet bool
	init   bool
	err    error
}

func (it *badgerIterator) Next() bool {
	if it.err != nil || it.it == nil {
		return false
	}
	if err := it.ctx.Err(); err != nil {
		it.err = err
		return false
	}
	if err := kvstore.SpendReadWork(it.ctx, 1); err != nil {
		it.err = err
		return false
	}
	if !it.init {
		it.it.Rewind()
		if it.start != nil {
			it.it.Seek(it.start)
		}
		it.init = true
	} else {
		it.it.Next()
	}

	if !it.it.Valid() {
		return false
	}

	// Check end bound
	if it.endSet {
		key := it.it.Item().Key()
		if bytes.Compare(key, it.end) >= 0 {
			return false
		}
	}

	return true
}

func (it *badgerIterator) Key() []byte {
	if it.err != nil || it.it == nil || !it.it.Valid() {
		return nil
	}
	return it.it.Item().KeyCopy(nil)
}

func (it *badgerIterator) Value() []byte {
	if it.err != nil || it.it == nil || !it.it.Valid() {
		return nil
	}
	if err := it.ctx.Err(); err != nil {
		it.err = err
		return nil
	}
	val, err := it.owner.readValue(it.it.Item())
	if err != nil {
		it.err = err
		return nil
	}
	return val
}

func (it *badgerIterator) Err() error {
	return it.err
}

func (it *badgerIterator) Close() {
	if it.it != nil {
		it.it.Close()
		it.it = nil
	}
	if it.txn != nil {
		it.txn.Discard()
		it.txn = nil
		if it.owner.readers.Add(-1) == 0 {
			it.owner.tryCollectLargeValues()
		}
	}
}

// badgerBatch owns its inputs until one logical atomic commit. Small batches
// use one Badger transaction; large batches use the recoverable undo protocol.
type badgerBatch struct {
	mu       sync.Mutex
	owner    *KV
	ops      []badgerBatchOp
	finished bool
}

type badgerBatchOp struct {
	delete   bool
	external bool
	key      []byte
	value    []byte
}

func (b *badgerBatch) Put(key, value []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished || b.owner == nil {
		return context.Canceled
	}
	b.ops = append(b.ops, badgerBatchOp{key: append([]byte(nil), key...), value: append([]byte(nil), value...)})
	return nil
}

func (b *badgerBatch) Delete(key []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished || b.owner == nil {
		return context.Canceled
	}
	b.ops = append(b.ops, badgerBatchOp{delete: true, key: append([]byte(nil), key...)})
	return nil
}

func (b *badgerBatch) Commit(ctx context.Context) error {
	b.mu.Lock()
	if b.finished || b.owner == nil {
		b.mu.Unlock()
		return context.Canceled
	}
	owner := b.owner
	ops := b.ops
	b.finished = true
	b.owner = nil
	b.ops = nil
	b.mu.Unlock()
	return owner.commitBatch(ctx, ops)
}

func (b *badgerBatch) Cancel() {
	b.mu.Lock()
	b.finished = true
	b.owner = nil
	b.ops = nil
	b.mu.Unlock()
}

// Ensure KV implements kvstore.KVStore.
var _ kvstore.KVStore = (*KV)(nil)
