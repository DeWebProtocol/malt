package materializationcache

import (
	"container/heap"
	"container/list"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/auth/arcset/materializer"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/maltcid"
)

const (
	defaultMemoryBytes      = int64(128 << 20)
	defaultDiskPayloadBytes = int64(1 << 30)
	defaultDiskEntries      = 128 << 10
	defaultWriteQueue       = 256
	startupDeleteBatch      = 512
	maxRecordIDBytes        = 512
)

// Config bounds the derived materialization cache. The authoritative ArcTable
// remains in a separate store and is never modified through this cache.
type Config struct {
	MemoryBytes int64
	// DiskPayloadBytes is a logical budget for encoded packed records. It is
	// not a filesystem quota: KV keys, metadata, LSM tables, and value-log
	// space remain subject to the cache store's compaction and GC policy.
	DiskPayloadBytes int64
	// DiskEntries independently bounds resident disk-index metadata. The
	// payload budget alone is insufficient for sparse records because every
	// record also retains an ID, map entry, metadata object, and FIFO node.
	// Values above DefaultConfig().DiskEntries are clamped to that hard cap.
	DiskEntries int
	WriteQueue  int
}

func DefaultConfig() Config {
	return Config{
		MemoryBytes:      defaultMemoryBytes,
		DiskPayloadBytes: defaultDiskPayloadBytes,
		DiskEntries:      defaultDiskEntries,
		WriteQueue:       defaultWriteQueue,
	}
}

type diskMeta struct {
	id      string
	created int64
	size    int64
	order   *list.Element
}

type diskMetaHeap []*diskMeta

func (h diskMetaHeap) Len() int { return len(h) }
func (h diskMetaHeap) Less(i, j int) bool {
	if h[i].created == h[j].created {
		return h[i].id < h[j].id
	}
	return h[i].created < h[j].created
}
func (h diskMetaHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *diskMetaHeap) Push(value any) {
	*h = append(*h, value.(*diskMeta))
}
func (h *diskMetaHeap) Pop() any {
	old := *h
	last := len(old) - 1
	value := old[last]
	old[last] = nil
	*h = old[:last]
	return value
}

type writeKind uint8

const (
	writePut writeKind = iota + 1
	writeDelete
)

type writeRequest struct {
	kind    writeKind
	id      string
	value   []byte
	created int64
}

type loadCall struct {
	done   chan struct{}
	record *nodeRecord
	err    error
}

// Cache is a process-wide, root-keyed read-through cache shared by every
// execution scope. Disk records are packed, sparse node vectors in a dedicated
// cache KV store; memory records are bounded by approximate retained bytes.
type Cache struct {
	store    kvstore.KVStore
	lru      *byteLRU
	backends map[maltcid.BackendKind]commitment.Backend

	maxDiskPayloadBytes int64
	maxDiskEntries      int
	diskMu              sync.Mutex
	diskPayloadBytes    int64
	diskOrder           *list.List
	disk                map[string]*diskMeta

	flightMu sync.Mutex
	inflight map[string]*loadCall

	writes    chan writeRequest
	writeMu   sync.Mutex
	closed    bool
	worker    sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

// New opens the cache index without loading packed node records into memory.
func New(ctx context.Context, store kvstore.KVStore, config Config, backends map[maltcid.BackendKind]commitment.Backend) (*Cache, error) {
	if store == nil {
		return nil, fmt.Errorf("materialization cache store is nil")
	}
	if len(backends) == 0 {
		return nil, fmt.Errorf("materialization cache commitment backends are empty")
	}
	validatedBackends := make(map[maltcid.BackendKind]commitment.Backend, len(backends))
	for kind, scheme := range backends {
		if kind == "" || kind == maltcid.BackendKindUnknown || scheme == nil || scheme.MaxValues() <= 0 {
			return nil, fmt.Errorf("materialization cache commitment backend %q is invalid", kind)
		}
		validatedBackends[kind] = scheme
	}
	defaults := DefaultConfig()
	if config.MemoryBytes <= 0 {
		config.MemoryBytes = defaults.MemoryBytes
	}
	if config.DiskPayloadBytes <= 0 {
		config.DiskPayloadBytes = defaults.DiskPayloadBytes
	}
	if config.DiskEntries <= 0 || config.DiskEntries > defaults.DiskEntries {
		config.DiskEntries = defaults.DiskEntries
	}
	if config.WriteQueue <= 0 {
		config.WriteQueue = defaults.WriteQueue
	}
	cache := &Cache{
		store: store, lru: newByteLRU(config.MemoryBytes), backends: validatedBackends,
		maxDiskPayloadBytes: config.DiskPayloadBytes, maxDiskEntries: config.DiskEntries,
		diskOrder: list.New(), disk: make(map[string]*diskMeta), inflight: make(map[string]*loadCall), writes: make(chan writeRequest, config.WriteQueue),
	}
	if err := cache.loadDiskIndex(ctx); err != nil {
		return nil, err
	}
	cache.worker.Add(1)
	go cache.runWriter()
	return cache, nil
}

func (c *Cache) fetch(ctx context.Context, next materializer.NodeLookup, namespace string, ref maltcid.NodeRef) ([]commitment.Cell, error) {
	if _, err := ref.Bytes(); err != nil {
		return nil, err
	}
	profile, err := maltcid.Profile(ref.Profile)
	if err != nil {
		return nil, err
	}
	id := recordID(namespace, ref)
	record, err := c.load(ctx, id, ref, profile.Slots, next)
	if err != nil {
		return nil, err
	}
	return record.result(), nil
}

func (c *Cache) load(ctx context.Context, id string, ref maltcid.NodeRef, width int, next materializer.NodeLookup) (*nodeRecord, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		started := time.Now()
		c.flightMu.Lock()
		if err := ctx.Err(); err != nil {
			c.flightMu.Unlock()
			return nil, err
		}
		if record, ok := c.lru.get(id); ok {
			c.flightMu.Unlock()
			recordPhase(ctx, observability.PhaseMaterializationCacheMemoryHit, started, uint64(width), uint64(record.size))
			return record, nil
		}
		existing := c.inflight[id]
		if existing == nil {
			call := &loadCall{done: make(chan struct{})}
			c.inflight[id] = call
			c.flightMu.Unlock()

			call.record, call.err = c.loadOne(ctx, id, ref, width, next)
			c.flightMu.Lock()
			delete(c.inflight, id)
			close(call.done)
			c.flightMu.Unlock()
			return call.record, call.err
		}
		c.flightMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-existing.done:
			if ctx.Err() == nil && (errors.Is(existing.err, context.Canceled) || errors.Is(existing.err, context.DeadlineExceeded)) {
				// A canceled leader must not fail an otherwise healthy waiter.
				// Re-enter the same lock-protected LRU/flight election.
				continue
			}
			return existing.record, existing.err
		}
	}
}

func (c *Cache) loadOne(ctx context.Context, id string, ref maltcid.NodeRef, width int, next materializer.NodeLookup) (*nodeRecord, error) {
	started := time.Now()
	encoded, diskErr := c.store.Get(ctx, dataKey(id))
	if diskErr == nil {
		record, err := decodeNodeRecord(encoded, ref)
		if err == nil && c.validateRecord(ctx, record) == nil {
			c.lru.add(id, record)
			recordPhase(ctx, observability.PhaseMaterializationCacheDiskHit, started, uint64(width), uint64(len(encoded)))
			return record, nil
		}
		c.enqueue(writeRequest{kind: writeDelete, id: id})
	} else if !errors.Is(diskErr, kvstore.ErrNotFound) && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	started = time.Now()
	request := ref
	request.Commitment = append([]byte(nil), ref.Commitment...)
	values, err := next.GetNode(ctx, request)
	var loadedBytes uint64
	for _, value := range values {
		loadedBytes += uint64(len(value))
	}
	recordPhase(ctx, observability.PhaseMaterializationSourceRead, started, uint64(width), loadedBytes)
	if err != nil {
		return nil, err
	}
	record, err := newNodeRecord(ref, values)
	if err != nil {
		return record, err
	}
	if err := c.validateRecord(ctx, record); err != nil {
		// The ArcTable remains authoritative. Do not poison either cache tier
		// with a root-inconsistent source result; return it so Core preserves
		// its normal fail-closed commitment error for this request.
		return record, nil
	}
	c.lru.add(id, record)
	encoded, err = encodeNodeRecord(record)
	if err == nil {
		c.enqueue(writeRequest{kind: writePut, id: id, value: encoded, created: time.Now().UnixNano()})
	}
	return record, nil
}

func (c *Cache) validateRecord(ctx context.Context, record *nodeRecord) error {
	started := time.Now()
	var items, bytes uint64
	if record != nil {
		items = uint64(record.width)
		bytes = uint64(record.size)
	}
	defer func() { recordPhase(ctx, observability.PhaseMaterializationCacheValidate, started, items, bytes) }()

	if record == nil || record.width <= 0 {
		return fmt.Errorf("invalid materialization cache record")
	}
	return c.validateAuthenticationRecord(ctx, record, record.ref)
}

func recordPhase(ctx context.Context, phase observability.Phase, started time.Time, items, bytes uint64) {
	duration := time.Since(started)
	var nanos uint64
	if duration > 0 {
		nanos = uint64(duration)
	}
	observability.Record(ctx, observability.Sample{Phase: phase, DurationNS: nanos, Operations: 1, Items: items, Bytes: bytes})
}

func (c *Cache) enqueue(request writeRequest) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.writes <- request:
	default:
		// Cache persistence is best-effort. A full queue must never delay proof
		// generation or change the authoritative ArcTable result.
	}
}

func (c *Cache) runWriter() {
	defer c.worker.Done()
	for request := range c.writes {
		switch request.kind {
		case writePut:
			c.persist(request)
		case writeDelete:
			c.deletePersisted(request.id)
		}
	}
}

func (c *Cache) persist(request writeRequest) {
	if len(request.id) == 0 || len(request.id) > maxRecordIDBytes || len(request.value) == 0 || int64(len(request.value)) > c.maxDiskPayloadBytes {
		return
	}
	c.diskMu.Lock()
	defer c.diskMu.Unlock()

	previous := c.disk[request.id]
	projected := c.diskPayloadBytes + int64(len(request.value))
	projectedEntries := len(c.disk) + 1
	if previous != nil {
		projected -= previous.size
		projectedEntries--
	}
	var victims []*diskMeta
	for element := c.diskOrder.Front(); (projected > c.maxDiskPayloadBytes || projectedEntries > c.maxDiskEntries) && element != nil; element = element.Next() {
		value := element.Value.(*diskMeta)
		if value.id == request.id {
			continue
		}
		projected -= value.size
		projectedEntries--
		victims = append(victims, value)
	}
	if projected > c.maxDiskPayloadBytes || projectedEntries > c.maxDiskEntries {
		return
	}

	batch := c.store.Batch()
	if err := batch.Put(dataKey(request.id), request.value); err != nil {
		batch.Cancel()
		return
	}
	if err := batch.Put(metaKey(request.id), encodeMeta(request.created, int64(len(request.value)))); err != nil {
		batch.Cancel()
		return
	}
	for _, victim := range victims {
		if err := batch.Delete(dataKey(victim.id)); err != nil {
			batch.Cancel()
			return
		}
		if err := batch.Delete(metaKey(victim.id)); err != nil {
			batch.Cancel()
			return
		}
	}
	if err := batch.Commit(context.Background()); err != nil {
		batch.Cancel()
		return
	}
	for _, victim := range victims {
		delete(c.disk, victim.id)
		c.diskOrder.Remove(victim.order)
	}
	if previous != nil {
		delete(c.disk, previous.id)
		c.diskOrder.Remove(previous.order)
	}
	value := &diskMeta{id: request.id, created: request.created, size: int64(len(request.value))}
	value.order = c.diskOrder.PushBack(value)
	c.disk[request.id] = value
	c.diskPayloadBytes = projected
}

func (c *Cache) deletePersisted(id string) {
	c.diskMu.Lock()
	defer c.diskMu.Unlock()
	batch := c.store.Batch()
	if err := batch.Delete(dataKey(id)); err != nil {
		batch.Cancel()
		return
	}
	if err := batch.Delete(metaKey(id)); err != nil {
		batch.Cancel()
		return
	}
	if err := batch.Commit(context.Background()); err != nil {
		batch.Cancel()
		return
	}
	if previous, ok := c.disk[id]; ok {
		delete(c.disk, id)
		c.diskOrder.Remove(previous.order)
		c.diskPayloadBytes -= previous.size
	}
}

func (c *Cache) loadDiskIndex(ctx context.Context) error {
	iterator := c.store.NewIterator(ctx, metaKeyPrefix, kvstore.PrefixEnd(metaKeyPrefix))
	metas := make(diskMetaHeap, 0, min(c.maxDiskEntries, 1024))
	heap.Init(&metas)
	var payloadBytes int64
	for iterator.Next() {
		key := iterator.Key()
		if !strings.HasPrefix(string(key), string(metaKeyPrefix)) {
			iterator.Close()
			return fmt.Errorf("materialization cache iterator escaped metadata prefix")
		}
		created, size, ok := decodeMeta(iterator.Value())
		if !ok || size > c.maxDiskPayloadBytes {
			continue
		}
		rawID := key[len(metaKeyPrefix):]
		if len(rawID) == 0 || len(rawID) > maxRecordIDBytes {
			continue
		}
		id := string(rawID)
		value := &diskMeta{id: id, created: created, size: size}
		heap.Push(&metas, value)
		payloadBytes += size
		for metas.Len() > c.maxDiskEntries {
			evicted := heap.Pop(&metas).(*diskMeta)
			payloadBytes -= evicted.size
		}
	}
	if err := iterator.Err(); err != nil {
		iterator.Close()
		return err
	}
	iterator.Close()

	sort.Slice(metas, func(i, j int) bool {
		if metas[i].created == metas[j].created {
			return metas[i].id < metas[j].id
		}
		return metas[i].created < metas[j].created
	})
	cutoff := 0
	for payloadBytes > c.maxDiskPayloadBytes && cutoff < len(metas) {
		payloadBytes -= metas[cutoff].size
		metas[cutoff] = nil
		cutoff++
	}
	metas = metas[cutoff:]
	retained := make(map[string]struct{}, len(metas))
	for _, value := range metas {
		value.order = c.diskOrder.PushBack(value)
		c.disk[value.id] = value
		retained[value.id] = struct{}{}
	}
	c.diskPayloadBytes = payloadBytes
	return c.pruneDiskIndex(ctx, retained)
}

func (c *Cache) pruneDiskIndex(ctx context.Context, retained map[string]struct{}) error {
	iterator := c.store.NewIterator(ctx, metaKeyPrefix, kvstore.PrefixEnd(metaKeyPrefix))
	batch := c.store.Batch()
	pending := 0
	commit := func() error {
		if pending == 0 {
			return nil
		}
		if err := batch.Commit(ctx); err != nil {
			batch.Cancel()
			return err
		}
		batch = c.store.Batch()
		pending = 0
		return nil
	}
	for iterator.Next() {
		key := iterator.Key()
		if !strings.HasPrefix(string(key), string(metaKeyPrefix)) {
			iterator.Close()
			batch.Cancel()
			return fmt.Errorf("materialization cache iterator escaped metadata prefix")
		}
		id := string(key[len(metaKeyPrefix):])
		if _, ok := retained[id]; ok {
			continue
		}
		if err := batch.Delete(dataKey(id)); err != nil {
			iterator.Close()
			batch.Cancel()
			return err
		}
		if err := batch.Delete(metaKey(id)); err != nil {
			iterator.Close()
			batch.Cancel()
			return err
		}
		pending++
		if pending >= startupDeleteBatch {
			if err := commit(); err != nil {
				iterator.Close()
				return err
			}
		}
	}
	if err := iterator.Err(); err != nil {
		iterator.Close()
		batch.Cancel()
		return err
	}
	iterator.Close()
	if err := commit(); err != nil {
		return err
	}
	batch.Cancel()
	return nil
}

// Close drains accepted asynchronous writes, then closes the dedicated cache
// store. It is safe to call more than once.
func (c *Cache) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.writeMu.Lock()
		c.closed = true
		close(c.writes)
		c.writeMu.Unlock()
		c.worker.Wait()
		c.closeErr = c.store.Close()
	})
	return c.closeErr
}

type lruValue struct {
	key    string
	record *nodeRecord
	size   int64
}

type byteLRU struct {
	mu      sync.Mutex
	maxSize int64
	size    int64
	order   *list.List
	values  map[string]*list.Element
}

func newByteLRU(maxSize int64) *byteLRU {
	return &byteLRU{maxSize: maxSize, order: list.New(), values: make(map[string]*list.Element)}
}

func (l *byteLRU) get(key string) (*nodeRecord, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	element := l.values[key]
	if element == nil {
		return nil, false
	}
	l.order.MoveToFront(element)
	return element.Value.(*lruValue).record, true
}

func (l *byteLRU) add(key string, record *nodeRecord) {
	if record == nil || record.size <= 0 || record.size > l.maxSize {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if existing := l.values[key]; existing != nil {
		value := existing.Value.(*lruValue)
		l.size -= value.size
		value.record, value.size = record, record.size
		l.size += value.size
		l.order.MoveToFront(existing)
	} else {
		value := &lruValue{key: key, record: record, size: record.size}
		l.values[key] = l.order.PushFront(value)
		l.size += value.size
	}
	for l.size > l.maxSize {
		oldest := l.order.Back()
		if oldest == nil {
			break
		}
		value := oldest.Value.(*lruValue)
		delete(l.values, value.key)
		l.size -= value.size
		l.order.Remove(oldest)
	}
}
