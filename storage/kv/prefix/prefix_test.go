package prefix

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"

	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/badger"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
)

func TestKVPrefixesPointOperations(t *testing.T) {
	ctx := context.Background()
	base := memory.New()
	view := New(base, []byte("cas/"))

	if err := view.Put(ctx, []byte("block/a"), []byte("payload")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := base.Get(ctx, []byte("block/a")); err != kvstore.ErrNotFound {
		t.Fatalf("base unprefixed Get error = %v, want ErrNotFound", err)
	}
	got, err := base.Get(ctx, []byte("cas/block/a"))
	if err != nil {
		t.Fatalf("base prefixed Get: %v", err)
	}
	if string(got) != "payload" {
		t.Fatalf("prefixed payload = %q, want payload", got)
	}
}

func TestKVStripsIteratorAndBatchGetKeys(t *testing.T) {
	ctx := context.Background()
	base := memory.New()
	view := New(base, []byte("cas/"))

	if err := view.Put(ctx, []byte("a"), []byte("one")); err != nil {
		t.Fatalf("Put a: %v", err)
	}
	if err := view.Put(ctx, []byte("b"), []byte("two")); err != nil {
		t.Fatalf("Put b: %v", err)
	}
	if err := base.Put(ctx, []byte("other"), []byte("skip")); err != nil {
		t.Fatalf("base Put: %v", err)
	}

	found, err := view.BatchGet(ctx, [][]byte{[]byte("a"), []byte("missing"), []byte("b")})
	if err != nil {
		t.Fatalf("BatchGet: %v", err)
	}
	if got := map[string]string{
		"a": string(found["a"]),
		"b": string(found["b"]),
	}; !reflect.DeepEqual(got, map[string]string{"a": "one", "b": "two"}) {
		t.Fatalf("BatchGet = %#v", got)
	}
	if _, ok := found["cas/a"]; ok {
		t.Fatalf("BatchGet returned prefixed key")
	}

	var keys []string
	it := view.NewIterator(ctx, nil, nil)
	defer it.Close()
	for it.Next() {
		keys = append(keys, string(it.Key()))
	}
	if err := it.Err(); err != nil {
		t.Fatalf("iterator error: %v", err)
	}
	if !reflect.DeepEqual(keys, []string{"a", "b"}) {
		t.Fatalf("iterator keys = %#v, want [a b]", keys)
	}
}

func TestKVIteratorUsesStartAsLowerBound(t *testing.T) {
	ctx := context.Background()
	base, err := badger.New(badger.WithInMemory(true))
	if err != nil {
		t.Fatalf("badger.New: %v", err)
	}
	defer base.Close()
	view := New(base, []byte("cas/"))

	for key, value := range map[string]string{
		"block/a": "one",
		"block/b": "two",
		"foo":     "skip",
	} {
		if err := view.Put(ctx, []byte(key), []byte(value)); err != nil {
			t.Fatalf("Put %s: %v", key, err)
		}
	}

	var keys []string
	it := view.NewIterator(ctx, []byte("block/"), nil)
	defer it.Close()
	for it.Next() {
		keys = append(keys, string(it.Key()))
	}
	if err := it.Err(); err != nil {
		t.Fatalf("iterator error: %v", err)
	}
	if !reflect.DeepEqual(keys, []string{"block/a", "block/b", "foo"}) {
		t.Fatalf("iterator keys = %#v, want [block/a block/b foo]", keys)
	}
}

func TestKVIteratorConstrainsInnerRangeToView(t *testing.T) {
	base := &recordingStore{KVStore: memory.New()}
	view := New(base, []byte("cas/"))
	it := view.NewIterator(t.Context(), []byte("block/"), nil)
	it.Close()

	if want := []byte("cas/block/"); !bytes.Equal(base.start, want) {
		t.Fatalf("inner start = %q, want %q", base.start, want)
	}
	if want := kvstore.PrefixEnd([]byte("cas/")); !bytes.Equal(base.end, want) {
		t.Fatalf("inner end = %q, want %q", base.end, want)
	}
}

func TestKVIteratorReportsKeyOutsideView(t *testing.T) {
	tests := []struct {
		name string
		iter *iterator
	}{
		{
			name: "prefix",
			iter: &iterator{
				inner:  &singleIterator{key: []byte("outside")},
				prefix: []byte("cas/"),
			},
		},
		{
			name: "lower-bound",
			iter: &iterator{
				inner:    &singleIterator{key: []byte("cas/a")},
				prefix:   []byte("cas/"),
				start:    []byte("b"),
				startSet: true,
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.iter.Next() {
				t.Fatal("iterator returned an out-of-view key")
			}
			if !errors.Is(test.iter.Err(), kvstore.ErrIteratorOutOfRange) {
				t.Fatalf("iterator error = %v, want ErrIteratorOutOfRange", test.iter.Err())
			}
			if test.iter.Next() {
				t.Fatal("iterator resumed after a range error")
			}
		})
	}
}

func TestKVPrefixesHasDeleteAndBatch(t *testing.T) {
	ctx := context.Background()
	base := memory.New()
	view := New(base, []byte("cas/"))

	batch := view.Batch()
	if err := batch.Put([]byte("a"), []byte("one")); err != nil {
		t.Fatalf("batch Put a: %v", err)
	}
	if err := batch.Put([]byte("b"), []byte("two")); err != nil {
		t.Fatalf("batch Put b: %v", err)
	}
	if err := batch.Commit(ctx); err != nil {
		t.Fatalf("batch Commit: %v", err)
	}

	exists, err := view.Has(ctx, []byte("a"))
	if err != nil {
		t.Fatalf("Has a: %v", err)
	}
	if !exists {
		t.Fatal("Has a = false, want true")
	}
	if exists, err := base.Has(ctx, []byte("a")); err != nil || exists {
		t.Fatalf("base Has unprefixed a = %v, %v; want false, nil", exists, err)
	}

	batch = view.Batch()
	if err := batch.Delete([]byte("a")); err != nil {
		t.Fatalf("batch Delete a: %v", err)
	}
	if err := batch.Commit(ctx); err != nil {
		t.Fatalf("delete batch Commit: %v", err)
	}
	if exists, err := view.Has(ctx, []byte("a")); err != nil || exists {
		t.Fatalf("Has deleted a = %v, %v; want false, nil", exists, err)
	}
	if exists, err := view.Has(ctx, []byte("b")); err != nil || !exists {
		t.Fatalf("Has b after deleting a = %v, %v; want true, nil", exists, err)
	}
}

func TestKVStripRejectsUnprefixedKey(t *testing.T) {
	view := New(memory.New(), []byte("cas/"))

	if got := view.strip([]byte("block/a")); got != nil {
		t.Fatalf("strip unprefixed key = %q, want nil", got)
	}
}

type recordingStore struct {
	kvstore.KVStore
	start []byte
	end   []byte
}

func (s *recordingStore) NewIterator(ctx context.Context, start, end []byte) kvstore.Iterator {
	s.start = append([]byte(nil), start...)
	s.end = append([]byte(nil), end...)
	return s.KVStore.NewIterator(ctx, start, end)
}

type singleIterator struct {
	key  []byte
	done bool
}

func (it *singleIterator) Next() bool {
	if it.done {
		return false
	}
	it.done = true
	return true
}

func (it *singleIterator) Key() []byte   { return it.key }
func (it *singleIterator) Value() []byte { return nil }
func (it *singleIterator) Err() error    { return nil }
func (it *singleIterator) Close()        {}
