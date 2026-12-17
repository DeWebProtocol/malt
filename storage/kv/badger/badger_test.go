package badger

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/dewebprotocol/malt-client/storage/kv"
	badgerdb "github.com/dgraph-io/badger/v4"
)

func TestScopeDatabasesUseSmallArenasAndRetainAtomicBatches(t *testing.T) {
	ctx := t.Context()
	var store *KV
	for range 3 {
		opened, err := New(WithPath(t.TempDir()), WithSmallFootprint())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = opened.Close() })
		store = opened
		o := store.db.Opts()
		if o.MemTableSize > 1<<20 || o.BlockCacheSize > 2<<20 || o.IndexCacheSize > 1<<20 || o.ValueLogFileSize > 8<<20 {
			t.Fatalf("unexpected scoped database budgets: memtable=%d block=%d index=%d value log=%d", o.MemTableSize, o.BlockCacheSize, o.IndexCacheSize, o.ValueLogFileSize)
		}
		logs, err := filepath.Glob(filepath.Join(o.Dir, "*.vlog"))
		if err != nil || len(logs) != 1 {
			t.Fatalf("empty database logs = %v, %v", logs, err)
		}
		if info, err := os.Stat(logs[0]); err != nil || info.Size() > 16<<20 {
			t.Fatalf("oversized empty value log: %v, %v", info, err)
		}
	}
	large := bytes.Repeat([]byte("v"), 2<<20)
	inline := bytes.Repeat([]byte("i"), 8<<10)
	batch := func() kvstore.Batch {
		b := store.Batch()
		if err := b.Put([]byte("large"), large); err != nil {
			t.Fatal(err)
		}
		for i := range 64 {
			if err := b.Put([]byte(fmt.Sprint(i)), inline); err != nil {
				t.Fatal(err)
			}
		}
		return b
	}
	injected := errors.New("injected scoped batch failure")
	store.afterChunk = func(i int) error {
		if i == 0 {
			return injected
		}
		return nil
	}
	if err := batch().Commit(ctx); !errors.Is(err, injected) {
		t.Fatal("batch did not span transactions", err)
	}
	if ok, err := store.Has(ctx, []byte("large")); err != nil || ok {
		t.Fatal("partial batch", err)
	}
	store.afterChunk = nil
	if err := batch().Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, []byte("large"))
	if err != nil || !bytes.Equal(got, large) {
		t.Fatal("large value round trip", err)
	}
}

func TestScopedLargeValuesSurviveRollbackReopenAndReaders(t *testing.T) {
	dir := t.TempDir()
	open := func() *KV {
		db, err := New(WithPath(dir), WithSmallFootprint())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	ctx, key := t.Context(), []byte("large")
	data := bytes.Repeat([]byte("x"), scopedValueLogSize+1)
	db := open()
	if err := db.Put(ctx, key, data); err != nil {
		t.Fatal(err)
	}
	// Simulate an interrupted multi-transaction overwrite with a prepared undo.
	before := db.db.NewTransaction(false)
	ops := []badgerBatchOp{{key: key, value: []byte("partial")}}
	err := db.writeJournal(ctx, before, ops)
	before.Discard()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.commitOperations(ctx, ops); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	got, err := db.BatchGet(ctx, [][]byte{key})
	if err != nil || !bytes.Equal(got[string(key)], data) {
		t.Fatal("recovered large value differs", err)
	}
	it := db.NewIterator(ctx, nil, nil)
	defer it.Close()
	if err := db.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if !it.Next() || !bytes.Equal(it.Value(), data) || it.Next() || it.Err() != nil {
		t.Fatal("iterator lost its original large value", it.Err())
	}
	it.Close()
	if files, err := filepath.Glob(filepath.Join(dir, largeValueDir, "*")); err != nil || len(files) != 0 {
		t.Fatalf("unreferenced files after reader closed: %v, %v", files, err)
	}
}

func TestScopedLargeValuesShareFilesAndDiscardFailedWrites(t *testing.T) {
	dir := t.TempDir()
	db, err := New(WithPath(dir), WithSmallFootprint())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	data := bytes.Repeat([]byte("x"), scopedValueLogSize+1)
	for _, name := range []string{"first", "second"} {
		if err := db.Put(ctx, []byte(name), data); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Delete(ctx, []byte("first")); err != nil {
		t.Fatal(err)
	}
	changed := bytes.Clone(data)
	changed[0]++
	batch := db.Batch()
	if err := batch.Put([]byte("second"), changed); err != nil {
		t.Fatal(err)
	}
	if err := batch.Put([]byte("!badger!reserved"), nil); err != nil {
		t.Fatal(err)
	}
	if err := batch.Commit(ctx); !errors.Is(err, badgerdb.ErrInvalidKey) {
		t.Fatal("invalid batch", err)
	}
	if got, err := db.Get(ctx, []byte("second")); err != nil || !bytes.Equal(got, data) {
		t.Fatal("lost previous large value", err)
	}
	files, err := os.ReadDir(filepath.Join(dir, largeValueDir))
	if err != nil || len(files) != 1 {
		t.Fatalf("files after shared deletion and failed overwrite: %v, %v", files, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	valueDir := filepath.Join(dir, largeValueDir)
	if err := os.Rename(valueDir, valueDir+".held"); err != nil {
		t.Fatal(err)
	}
	if reopened, err := New(WithPath(dir), WithSmallFootprint()); !errors.Is(err, os.ErrNotExist) {
		if reopened != nil {
			_ = reopened.Close()
		}
		t.Fatalf("opened a database missing its referenced values: %v", err)
	}
}

func TestBadgerKV(t *testing.T) {
	store, err := New(WithInMemory(true))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	ctx := context.Background()

	// Test Put and Get
	err = store.Put(ctx, []byte("key1"), []byte("value1"))
	if err != nil {
		t.Fatalf("Put failed: %v", err)
	}

	val, err := store.Get(ctx, []byte("key1"))
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if string(val) != "value1" {
		t.Errorf("Expected 'value1', got '%s'", val)
	}

	// Test Has
	has, err := store.Has(ctx, []byte("key1"))
	if err != nil || !has {
		t.Error("Expected key1 to exist")
	}

	has, err = store.Has(ctx, []byte("nonexistent"))
	if err != nil || has {
		t.Error("Expected nonexistent to not exist")
	}

	// Test Delete
	err = store.Delete(ctx, []byte("key1"))
	if err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	_, err = store.Get(ctx, []byte("key1"))
	if err != kvstore.ErrNotFound {
		t.Errorf("Expected ErrNotFound, got %v", err)
	}

	// Test Batch
	batch := store.Batch()
	err = batch.Put([]byte("key2"), []byte("value2"))
	if err != nil {
		t.Fatalf("Batch.Put failed: %v", err)
	}
	err = batch.Commit(ctx)
	if err != nil {
		t.Fatalf("Batch.Commit failed: %v", err)
	}

	val, err = store.Get(ctx, []byte("key2"))
	if err != nil || string(val) != "value2" {
		t.Errorf("Expected 'value2', got '%s', err=%v", val, err)
	}

	// Close
	err = store.Close()
	if err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestBadgerDurableWritesAreSynchronous(t *testing.T) {
	store, err := New(WithPath(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if !store.db.Opts().SyncWrites {
		t.Fatal("disk-backed Badger KV disabled synchronous durable writes")
	}
}

func TestBadgerKVIterator(t *testing.T) {
	store, err := New(WithInMemory(true))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	ctx := context.Background()

	// Add some keys
	store.Put(ctx, []byte("key1"), []byte("value1"))
	store.Put(ctx, []byte("key2"), []byte("value2"))
	store.Put(ctx, []byte("key3"), []byte("value3"))

	// Test iterator
	iter := store.NewIterator(ctx, nil, nil)
	count := 0
	for iter.Next() {
		count++
	}
	if iter.Err() != nil {
		t.Errorf("Iterator error: %v", iter.Err())
	}
	if count != 3 {
		t.Errorf("Expected 3 keys, got %d", count)
	}
	iter.Close()

	// Test range iterator
	iter = store.NewIterator(ctx, []byte("key1"), []byte("key3"))
	count = 0
	for iter.Next() {
		count++
	}
	if count != 2 {
		t.Errorf("Expected 2 keys in range [key1, key3), got %d", count)
	}
	iter.Close()

	cancelled, cancel := context.WithCancel(ctx)
	iter = store.NewIterator(cancelled, nil, nil)
	cancel()
	if iter.Next() || !errors.Is(iter.Err(), context.Canceled) {
		t.Fatalf("cancelled iterator err = %v", iter.Err())
	}
	iter.Close()

	store.Close()
}

func TestBadgerLargeBatchSurvivesRestart(t *testing.T) {
	path := t.TempDir()
	store, err := New(WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := store.Put(ctx, []byte("sentinel"), []byte("retained")); err != nil {
		t.Fatal(err)
	}

	batch := store.Batch()
	if err := batch.Delete([]byte("sentinel")); err != nil {
		t.Fatal(err)
	}
	value := bytes.Repeat([]byte{0x5a}, 512<<10)
	keys := make([][]byte, 32)
	for index := range keys {
		keys[index] = []byte(fmt.Sprintf("oversized-%02d", index))
		if err := batch.Put(keys[index], value); err != nil {
			t.Fatal(err)
		}
	}
	if err := batch.Commit(ctx); err != nil {
		t.Fatalf("large commit: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := New(WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if _, err := reopened.Get(ctx, []byte("sentinel")); !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatalf("deleted sentinel after restart: %v", err)
	}
	for _, key := range keys {
		if got, err := reopened.Get(ctx, key); err != nil || !bytes.Equal(got, value) {
			t.Fatalf("large batch key %q after restart: size=%d, err=%v", key, len(got), err)
		}
	}
}

func TestBadgerBatchIntermediateEntryErrorLeavesNoPartialWrites(t *testing.T) {
	store, err := New(WithInMemory(true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	batch := store.Batch()
	if err := batch.Put([]byte("before-error"), []byte("value")); err != nil {
		t.Fatal(err)
	}
	if err := batch.Put([]byte("!badger!reserved"), []byte("invalid")); err != nil {
		t.Fatal(err)
	}
	if err := batch.Put([]byte("after-error"), []byte("value")); err != nil {
		t.Fatal(err)
	}
	if err := batch.Commit(t.Context()); !errors.Is(err, badgerdb.ErrInvalidKey) {
		t.Fatalf("intermediate entry commit error = %v, want ErrInvalidKey", err)
	}
	for _, key := range [][]byte{[]byte("before-error"), []byte("after-error")} {
		if _, err := store.Get(t.Context(), key); !errors.Is(err, kvstore.ErrNotFound) {
			t.Fatalf("partial key %q persisted: %v", key, err)
		}
	}
}

func TestBadgerBatchSuccessfulMixedUpdateSurvivesRestart(t *testing.T) {
	path := t.TempDir()
	store, err := New(WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(t.Context(), []byte("delete-me"), []byte("old")); err != nil {
		t.Fatal(err)
	}
	batch := store.Batch()
	if err := batch.Delete([]byte("delete-me")); err != nil {
		t.Fatal(err)
	}
	if err := batch.Put([]byte("one"), []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := batch.Put([]byte("two"), []byte("second")); err != nil {
		t.Fatal(err)
	}
	if err := batch.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := New(WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if _, err := reopened.Get(t.Context(), []byte("delete-me")); !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatalf("deleted key after restart: %v", err)
	}
	for key, want := range map[string]string{"one": "first", "two": "second"} {
		got, err := reopened.Get(t.Context(), []byte(key))
		if err != nil || string(got) != want {
			t.Fatalf("%s after restart = %q, %v", key, got, err)
		}
	}
}
