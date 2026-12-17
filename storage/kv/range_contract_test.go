package kvstore_test

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"

	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/badger"
	"github.com/dewebprotocol/malt-client/storage/kv/fs"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-client/storage/kv/prefix"
)

var errReadWorkExhausted = errors.New("read work exhausted")

type readWorkBudget struct {
	remaining uint64
	spent     uint64
}

func (b *readWorkBudget) Spend(work uint64) error {
	if work > b.remaining {
		return errReadWorkExhausted
	}
	b.remaining -= work
	b.spent += work
	return nil
}

func TestIteratorRangeContract(t *testing.T) {
	factories := []struct {
		name string
		open func(*testing.T) kvstore.KVStore
	}{
		{
			name: "memory",
			open: func(t *testing.T) kvstore.KVStore {
				store := memory.New()
				t.Cleanup(func() { _ = store.Close() })
				return store
			},
		},
		{
			name: "badger",
			open: func(t *testing.T) kvstore.KVStore {
				store, err := badger.New(badger.WithInMemory(true))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				return store
			},
		},
		{
			name: "filesystem",
			open: func(t *testing.T) kvstore.KVStore {
				store, err := fs.New(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				return store
			},
		},
		{
			name: "prefix-view",
			open: func(t *testing.T) kvstore.KVStore {
				store := memory.New()
				t.Cleanup(func() { _ = store.Close() })
				return prefix.New(store, []byte("view/"))
			},
		},
	}

	keys := [][]byte{
		{0x00},
		{'a'},
		{'a', 0x00},
		{'a', 0xff},
		{'b'},
		{'b', 0x00},
		{0xff},
		{0xff, 0x00},
		{0xff, 0xff},
	}
	tests := []struct {
		name       string
		start, end []byte
		want       [][]byte
	}{
		{name: "unbounded", want: keys},
		{name: "lower-bound", start: []byte{'a', 0x00}, want: keys[2:]},
		{name: "upper-bound", end: []byte{'b'}, want: keys[:4]},
		{name: "half-open", start: []byte{'a', 0x00}, end: []byte{'b', 0x00}, want: keys[2:5]},
		{name: "empty-upper-bound", end: []byte{}, want: [][]byte{}},
		{name: "empty-range", start: []byte{'b'}, end: []byte{'b'}, want: [][]byte{}},
		{name: "reversed-range", start: []byte{'b'}, end: []byte{'a'}, want: [][]byte{}},
		{name: "prefix-a", start: []byte{'a'}, end: kvstore.PrefixEnd([]byte{'a'}), want: keys[1:4]},
		{name: "unbounded-ff-prefix", start: []byte{0xff}, end: kvstore.PrefixEnd([]byte{0xff}), want: keys[6:]},
	}

	for _, factory := range factories {
		t.Run(factory.name, func(t *testing.T) {
			store := factory.open(t)
			for _, key := range keys {
				if err := store.Put(t.Context(), key, key); err != nil {
					t.Fatalf("Put(%x): %v", key, err)
				}
			}

			for _, test := range tests {
				t.Run(test.name, func(t *testing.T) {
					got := collectRange(t, store, test.start, test.end)
					if !reflect.DeepEqual(got, test.want) {
						t.Fatalf("range [%x, %x) = %x, want %x", test.start, test.end, got, test.want)
					}
				})
			}
		})
	}
}

func TestReadWorkBudgetContract(t *testing.T) {
	factories := []struct {
		name  string
		eager bool
		open  func(*testing.T) kvstore.KVStore
	}{
		{
			name:  "memory",
			eager: true,
			open: func(t *testing.T) kvstore.KVStore {
				store := memory.New()
				t.Cleanup(func() { _ = store.Close() })
				return store
			},
		},
		{
			name: "badger",
			open: func(t *testing.T) kvstore.KVStore {
				store, err := badger.New(badger.WithInMemory(true))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				return store
			},
		},
		{
			name:  "filesystem",
			eager: true,
			open: func(t *testing.T) kvstore.KVStore {
				store, err := fs.New(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				return store
			},
		},
		{
			name:  "prefix-view",
			eager: true,
			open: func(t *testing.T) kvstore.KVStore {
				store := memory.New()
				t.Cleanup(func() { _ = store.Close() })
				return prefix.New(store, []byte("view/"))
			},
		},
	}

	for _, factory := range factories {
		t.Run(factory.name, func(t *testing.T) {
			store := factory.open(t)
			for _, key := range [][]byte{[]byte("a"), []byte("b"), []byte("c")} {
				if err := store.Put(t.Context(), key, key); err != nil {
					t.Fatal(err)
				}
			}

			for _, test := range []struct {
				name string
				read func(context.Context) error
			}{
				{name: "get", read: func(ctx context.Context) error {
					_, err := store.Get(ctx, []byte("a"))
					return err
				}},
				{name: "has", read: func(ctx context.Context) error {
					_, err := store.Has(ctx, []byte("a"))
					return err
				}},
			} {
				t.Run(test.name, func(t *testing.T) {
					budget := &readWorkBudget{}
					err := test.read(kvstore.WithReadWorkBudget(t.Context(), budget))
					if !errors.Is(err, errReadWorkExhausted) || budget.spent != 0 {
						t.Fatalf("read error = %v, spent = %d", err, budget.spent)
					}
				})
			}

			batchBudget := &readWorkBudget{remaining: 1}
			_, err := store.BatchGet(
				kvstore.WithReadWorkBudget(t.Context(), batchBudget),
				[][]byte{[]byte("a"), []byte("b")},
			)
			if !errors.Is(err, errReadWorkExhausted) || batchBudget.spent != 1 {
				t.Fatalf("BatchGet error = %v, spent = %d", err, batchBudget.spent)
			}

			iteratorBudget := &readWorkBudget{remaining: 2}
			iterator := store.NewIterator(
				kvstore.WithReadWorkBudget(t.Context(), iteratorBudget),
				nil,
				nil,
			)
			if factory.eager && !errors.Is(iterator.Err(), errReadWorkExhausted) {
				t.Fatalf("eager iterator construction error = %v", iterator.Err())
			}
			for iterator.Next() {
			}
			if !errors.Is(iterator.Err(), errReadWorkExhausted) || iteratorBudget.spent != 2 {
				t.Fatalf("iterator error = %v, spent = %d", iterator.Err(), iteratorBudget.spent)
			}
			iterator.Close()
		})
	}
}

func TestPrefixEnd(t *testing.T) {
	tests := []struct {
		prefix []byte
		want   []byte
	}{
		{prefix: nil, want: nil},
		{prefix: []byte{}, want: nil},
		{prefix: []byte("abc"), want: []byte("abd")},
		{prefix: []byte{'a', 0xff}, want: []byte{'b'}},
		{prefix: []byte{0xff}, want: nil},
		{prefix: []byte{0xff, 0xff}, want: nil},
	}
	for _, test := range tests {
		original := append([]byte(nil), test.prefix...)
		if got := kvstore.PrefixEnd(test.prefix); !bytes.Equal(got, test.want) {
			t.Errorf("PrefixEnd(%x) = %x, want %x", test.prefix, got, test.want)
		}
		if !bytes.Equal(test.prefix, original) {
			t.Fatalf("PrefixEnd mutated input: got %x, want %x", test.prefix, original)
		}
	}
}

func collectRange(t *testing.T, store kvstore.KVStore, start, end []byte) [][]byte {
	t.Helper()
	iter := store.NewIterator(context.Background(), start, end)
	defer iter.Close()
	keys := make([][]byte, 0)
	for iter.Next() {
		key := iter.Key()
		if !bytes.Equal(iter.Value(), key) {
			t.Fatalf("value for %x = %x", key, iter.Value())
		}
		keys = append(keys, key)
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iterator error: %v", err)
	}
	return keys
}
