package memory

import (
	"context"
	"errors"
	"testing"

	"github.com/dewebprotocol/malt-client/storage/kv"
)

func TestMemoryKV(t *testing.T) {
	store := New()
	ctx := context.Background()

	// Test Put and Get
	err := store.Put(ctx, []byte("key1"), []byte("value1"))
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
	err = batch.Put([]byte("key3"), []byte("value3"))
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

	// Test iterator
	iter := store.NewIterator(ctx, nil, nil)
	count := 0
	for iter.Next() {
		count++
	}
	if iter.Err() != nil {
		t.Errorf("Iterator error: %v", iter.Err())
	}
	if count != 2 {
		t.Errorf("Expected 2 keys, got %d", count)
	}
	iter.Close()

	// Close
	err = store.Close()
	if err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestIteratorKeepsValueSnapshotAndHonorsContext(t *testing.T) {
	store := New()
	if err := store.Put(t.Context(), []byte("key"), []byte("before")); err != nil {
		t.Fatal(err)
	}
	iter := store.NewIterator(t.Context(), nil, nil)
	if err := store.Put(t.Context(), []byte("key"), []byte("after")); err != nil {
		t.Fatal(err)
	}
	if !iter.Next() || string(iter.Value()) != "before" {
		t.Fatalf("iterator value = %q err=%v, want snapshot value", iter.Value(), iter.Err())
	}
	iter.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	iter = store.NewIterator(ctx, nil, nil)
	if iter.Next() || !errors.Is(iter.Err(), context.Canceled) {
		t.Fatalf("cancelled iterator Next=%v err=%v", iter.Next(), iter.Err())
	}
}
