package embedded

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/dewebprotocol/malt-client/storage/kv"
)

// materializationStagingKV is a read-through, write-buffered KVStore. ArcTable
// writes and the operation receipt remain invisible until Commit copies the
// complete overlay into one atomic batch of the durable base store.
type materializationStagingKV struct {
	base kvstore.KVStore
	mu   sync.RWMutex
	ops  map[string]materializationStagedValue
}

type materializationStagedValue struct {
	key     []byte
	value   []byte
	deleted bool
}

func newMaterializationStagingKV(base kvstore.KVStore) *materializationStagingKV {
	return &materializationStagingKV{base: base, ops: make(map[string]materializationStagedValue)}
}

// The overlay can depend on already-visible roots in the base. New staged
// entries become durable together in Commit.
func (s *materializationStagingKV) ConfirmDurable(ctx context.Context) error {
	return kvstore.ConfirmDurable(ctx, s.base)
}

func (s *materializationStagingKV) Get(ctx context.Context, key []byte) ([]byte, error) {
	s.mu.RLock()
	value, exists := s.ops[string(key)]
	s.mu.RUnlock()
	if exists {
		if value.deleted {
			return nil, kvstore.ErrNotFound
		}
		return append([]byte(nil), value.value...), nil
	}
	return s.base.Get(ctx, key)
}

func (s *materializationStagingKV) BatchGet(ctx context.Context, keys [][]byte) (map[string][]byte, error) {
	result := make(map[string][]byte, len(keys))
	for _, key := range keys {
		value, err := s.Get(ctx, key)
		if err == nil {
			result[string(key)] = value
			continue
		}
		if !errors.Is(err, kvstore.ErrNotFound) {
			return nil, err
		}
	}
	return result, nil
}

func (s *materializationStagingKV) Put(_ context.Context, key, value []byte) error {
	s.put(key, value)
	return nil
}

func (s *materializationStagingKV) Delete(_ context.Context, key []byte) error {
	s.delete(key)
	return nil
}

func (s *materializationStagingKV) Has(ctx context.Context, key []byte) (bool, error) {
	_, err := s.Get(ctx, key)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, kvstore.ErrNotFound) {
		return false, nil
	}
	return false, err
}

func (s *materializationStagingKV) NewIterator(ctx context.Context, start, end []byte) kvstore.Iterator {
	values := make(map[string]materializationStagedValue)
	base := s.base.NewIterator(ctx, start, end)
	for base.Next() {
		key := base.Key()
		values[string(key)] = materializationStagedValue{key: append([]byte(nil), key...), value: base.Value()}
	}
	err := base.Err()
	base.Close()
	if err != nil {
		return &materializationStagingIterator{ctx: ctx, index: -1, err: err}
	}

	s.mu.RLock()
	for raw, value := range s.ops {
		if start != nil && bytes.Compare(value.key, start) < 0 || end != nil && bytes.Compare(value.key, end) >= 0 {
			continue
		}
		if value.deleted {
			delete(values, raw)
			continue
		}
		values[raw] = materializationStagedValue{key: append([]byte(nil), value.key...), value: append([]byte(nil), value.value...)}
	}
	s.mu.RUnlock()

	entries := make([]materializationStagedValue, 0, len(values))
	for _, value := range values {
		entries = append(entries, value)
	}
	sort.Slice(entries, func(i, j int) bool { return bytes.Compare(entries[i].key, entries[j].key) < 0 })
	return &materializationStagingIterator{ctx: ctx, entries: entries, index: -1}
}

func (s *materializationStagingKV) Batch() kvstore.Batch {
	return &materializationStagingBatch{store: s}
}

func (s *materializationStagingKV) Close() error { return nil }

func (s *materializationStagingKV) Commit(ctx context.Context) error {
	s.mu.RLock()
	values := make([]materializationStagedValue, 0, len(s.ops))
	for _, value := range s.ops {
		values = append(values, materializationStagedValue{
			key: append([]byte(nil), value.key...), value: append([]byte(nil), value.value...), deleted: value.deleted,
		})
	}
	s.mu.RUnlock()
	sort.Slice(values, func(i, j int) bool { return bytes.Compare(values[i].key, values[j].key) < 0 })
	batch := s.base.Batch()
	for _, value := range values {
		var err error
		if value.deleted {
			err = batch.Delete(value.key)
		} else {
			err = batch.Put(value.key, value.value)
		}
		if err != nil {
			batch.Cancel()
			return err
		}
	}
	if err := batch.Commit(ctx); err != nil {
		batch.Cancel()
		return err
	}
	return nil
}

func (s *materializationStagingKV) put(key, value []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clonedKey := append([]byte(nil), key...)
	s.ops[string(clonedKey)] = materializationStagedValue{key: clonedKey, value: append([]byte(nil), value...)}
}

func (s *materializationStagingKV) delete(key []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clonedKey := append([]byte(nil), key...)
	s.ops[string(clonedKey)] = materializationStagedValue{key: clonedKey, deleted: true}
}

type materializationStagingBatch struct {
	store    *materializationStagingKV
	ops      []materializationStagedValue
	finished bool
}

func (b *materializationStagingBatch) Put(key, value []byte) error {
	if b.finished {
		return context.Canceled
	}
	b.ops = append(b.ops, materializationStagedValue{key: append([]byte(nil), key...), value: append([]byte(nil), value...)})
	return nil
}

func (b *materializationStagingBatch) Delete(key []byte) error {
	if b.finished {
		return context.Canceled
	}
	b.ops = append(b.ops, materializationStagedValue{key: append([]byte(nil), key...), deleted: true})
	return nil
}

func (b *materializationStagingBatch) Commit(ctx context.Context) error {
	if b.finished {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		b.finished = true
		b.ops = nil
		return err
	}
	for _, value := range b.ops {
		if value.deleted {
			b.store.delete(value.key)
		} else {
			b.store.put(value.key, value.value)
		}
	}
	b.finished = true
	b.ops = nil
	return nil
}

func (b *materializationStagingBatch) Cancel() {
	b.finished = true
	b.ops = nil
}

type materializationStagingIterator struct {
	ctx     context.Context
	entries []materializationStagedValue
	index   int
	err     error
}

func (i *materializationStagingIterator) Next() bool {
	if i.err != nil {
		return false
	}
	if err := i.ctx.Err(); err != nil {
		i.err = err
		return false
	}
	i.index++
	return i.index < len(i.entries)
}

func (i *materializationStagingIterator) Key() []byte {
	if i.index < 0 || i.index >= len(i.entries) {
		return nil
	}
	return append([]byte(nil), i.entries[i.index].key...)
}

func (i *materializationStagingIterator) Value() []byte {
	if i.index < 0 || i.index >= len(i.entries) {
		return nil
	}
	return append([]byte(nil), i.entries[i.index].value...)
}

func (i *materializationStagingIterator) Err() error { return i.err }

func (i *materializationStagingIterator) Close() { i.entries = nil }

var _ kvstore.KVStore = (*materializationStagingKV)(nil)
var _ kvstore.Batch = (*materializationStagingBatch)(nil)
