package fs_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/fs"
)

func TestFSKV(t *testing.T) {
	dir, err := os.MkdirTemp("", "malt-fs-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(dir)

	kv, err := fs.New(dir)
	if err != nil {
		t.Fatalf("Failed to create fs kv: %v", err)
	}
	defer kv.Close()

	ctx := context.Background()

	// Test Put and Get
	key := []byte("test-key")
	value := []byte("test-value")

	err = kv.Put(ctx, key, value)
	if err != nil {
		t.Fatalf("Put failed: %v", err)
	}

	got, err := kv.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}

	if string(got) != string(value) {
		t.Errorf("Expected %s, got %s", value, got)
	}

	// Test Has
	has, err := kv.Has(ctx, key)
	if err != nil {
		t.Fatalf("Has failed: %v", err)
	}
	if !has {
		t.Error("Key should exist")
	}

	// Test non-existent key
	_, err = kv.Get(ctx, []byte("nonexistent"))
	if err != kvstore.ErrNotFound {
		t.Errorf("Expected ErrNotFound, got %v", err)
	}

	has, err = kv.Has(ctx, []byte("nonexistent"))
	if err != nil {
		t.Fatalf("Has failed: %v", err)
	}
	if has {
		t.Error("Key should not exist")
	}

	// Test Delete
	err = kv.Delete(ctx, key)
	if err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	has, err = kv.Has(ctx, key)
	if err != nil {
		t.Fatalf("Has failed: %v", err)
	}
	if has {
		t.Error("Key should not exist after delete")
	}
}

func TestGenerationalFSKVUsesIncrementalGenerationsAndStrictQuiescence(t *testing.T) {
	dir := t.TempDir()
	store, err := fs.NewGenerational(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 32; i++ {
		batch := store.Batch()
		if err := batch.Put([]byte("stable"), []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
		if err := batch.Put([]byte("deleted"), []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			if err := batch.Delete([]byte("deleted")); err != nil {
				t.Fatal(err)
			}
		}
		if err := batch.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "INDEX.json")); !os.IsNotExist(err) {
		t.Fatalf("generational mode created snapshot index: %v", err)
	}
	generations, err := os.ReadDir(filepath.Join(dir, "generations"))
	if err != nil {
		t.Fatal(err)
	}
	if len(generations) != 32 {
		t.Fatalf("generation files = %d, want 32", len(generations))
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	objects, err := os.ReadDir(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 {
		t.Fatalf("objects after strict quiescence = %d, want 1", len(objects))
	}
	orphanObject := filepath.Join(dir, "objects", strings.Repeat("0", 64))
	if err := os.WriteFile(orphanObject, []byte("orphan"), 0o644); err != nil {
		t.Fatal(err)
	}
	orphanGeneration := filepath.Join(dir, "generations", "00000000000000000033.json")
	if err := os.WriteFile(orphanGeneration, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	reopened, err := fs.NewGenerational(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Get(t.Context(), []byte("stable"))
	if err != nil || len(got) != 1 || got[0] != 31 {
		t.Fatalf("reopened stable value = %v, %v", got, err)
	}
	if _, err := reopened.Get(t.Context(), []byte("deleted")); !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatalf("reopened deleted key error = %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphanObject); !os.IsNotExist(err) {
		t.Fatalf("orphan object survived strict recovery: %v", err)
	}
	if _, err := os.Stat(orphanGeneration); !os.IsNotExist(err) {
		t.Fatalf("orphan generation survived strict recovery: %v", err)
	}
}

func TestGenerationalFSKVFailsClosedOnUnexpectedGenerationEntry(t *testing.T) {
	dir := t.TempDir()
	store, err := fs.NewGenerational(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "generations", "unexpected"), 0o755); err != nil {
		t.Fatal(err)
	}
	if reopened, err := fs.NewGenerational(dir); err == nil {
		_ = reopened.Close()
		t.Fatal("unexpected generation entry was accepted")
	}
}

func TestGenerationalFSKVFailsClosedOnNonCanonicalGenerationKey(t *testing.T) {
	dir := t.TempDir()
	store, err := fs.NewGenerational(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(t.Context(), []byte{0xab}, []byte("value")); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	generation := filepath.Join(dir, "generations", "00000000000000000001.json")
	raw, err := os.ReadFile(generation)
	if err != nil {
		t.Fatal(err)
	}
	mutated := strings.Replace(string(raw), `"key":"ab"`, `"key":"AB"`, 1)
	if mutated == string(raw) {
		t.Fatal("generation fixture did not contain expected canonical key")
	}
	if err := os.WriteFile(generation, []byte(mutated), 0o644); err != nil {
		t.Fatal(err)
	}
	if reopened, err := fs.NewGenerational(dir); err == nil {
		_ = reopened.Close()
		t.Fatal("non-canonical generation key was accepted")
	}
}

func TestGenerationalFSKVFailsClosedOnInvalidObjectNamespace(t *testing.T) {
	mutations := []struct {
		name   string
		mutate func(*testing.T, string, string)
	}{
		{name: "missing-referenced", mutate: func(t *testing.T, _ string, object string) {
			if err := os.Remove(object); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "corrupt-referenced", mutate: func(t *testing.T, _ string, object string) {
			if err := os.WriteFile(object, []byte("corrupt"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "symlink-referenced", mutate: func(t *testing.T, root string, object string) {
			if err := os.Remove(object); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(root, "outside")
			if err := os.WriteFile(target, []byte("value"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, object); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
		}},
		{name: "unexpected-directory", mutate: func(t *testing.T, root string, _ string) {
			if err := os.Mkdir(filepath.Join(root, "objects", "unexpected"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unexpected-file-name", mutate: func(t *testing.T, root string, _ string) {
			if err := os.WriteFile(filepath.Join(root, "objects", "not-a-digest"), []byte("orphan"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range mutations {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			store, err := fs.NewGenerational(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Put(t.Context(), []byte("key"), []byte("value")); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(filepath.Join(root, "objects"))
			if err != nil || len(entries) != 1 {
				t.Fatalf("objects=%d err=%v", len(entries), err)
			}
			test.mutate(t, root, filepath.Join(root, "objects", entries[0].Name()))
			if reopened, err := fs.NewGenerational(root); err == nil {
				_ = reopened.Close()
				t.Fatal("invalid generational object namespace was accepted")
			}
		})
	}
}

func TestFSKVIterator(t *testing.T) {
	dir, err := os.MkdirTemp("", "malt-fs-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(dir)

	kv, err := fs.New(dir)
	if err != nil {
		t.Fatalf("Failed to create fs kv: %v", err)
	}
	defer kv.Close()

	ctx := context.Background()

	// Put multiple keys
	keys := [][]byte{
		[]byte("key-a"),
		[]byte("key-b"),
		[]byte("key-c"),
	}

	for i, key := range keys {
		value := []byte{byte(i)}
		err = kv.Put(ctx, key, value)
		if err != nil {
			t.Fatalf("Put failed: %v", err)
		}
	}

	// Create the iterator before mutating one value. It must retain the value
	// snapshot that existed at iterator creation.
	iter := kv.NewIterator(ctx, nil, nil)
	defer iter.Close()
	if err := kv.Put(ctx, keys[0], []byte("later")); err != nil {
		t.Fatal(err)
	}

	count := 0
	var first []byte
	for iter.Next() {
		if count == 0 {
			first = iter.Value()
		}
		count++
	}

	if iter.Err() != nil {
		t.Fatalf("Iterator error: %v", iter.Err())
	}

	if count != 3 {
		t.Errorf("Expected 3 keys, got %d", count)
	}
	if len(first) != 1 || first[0] != 0 {
		t.Fatalf("iterator observed post-snapshot value %q", first)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancelledIter := kv.NewIterator(cancelled, nil, nil)
	cancel()
	if cancelledIter.Next() || !errors.Is(cancelledIter.Err(), context.Canceled) {
		t.Fatalf("cancelled iterator err = %v", cancelledIter.Err())
	}
	cancelledIter.Close()
}

func TestFSKVBatch(t *testing.T) {
	dir, err := os.MkdirTemp("", "malt-fs-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(dir)

	kv, err := fs.New(dir)
	if err != nil {
		t.Fatalf("Failed to create fs kv: %v", err)
	}
	defer kv.Close()

	ctx := context.Background()

	batch := kv.Batch()

	err = batch.Put([]byte("batch-key-1"), []byte("value-1"))
	if err != nil {
		t.Fatalf("Batch Put failed: %v", err)
	}

	err = batch.Put([]byte("batch-key-2"), []byte("value-2"))
	if err != nil {
		t.Fatalf("Batch Put failed: %v", err)
	}

	err = batch.Commit(ctx)
	if err != nil {
		t.Fatalf("Batch Commit failed: %v", err)
	}

	// Verify both keys exist
	has1, _ := kv.Has(ctx, []byte("batch-key-1"))
	has2, _ := kv.Has(ctx, []byte("batch-key-2"))

	if !has1 || !has2 {
		t.Error("Both batch keys should exist")
	}

	// The atomically published index must survive a close/reopen as one batch.
	if err := kv.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := fs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if has, _ := reopened.Has(ctx, []byte("batch-key-1")); !has {
		t.Fatal("reopened store lost first batch key")
	}
	if has, _ := reopened.Has(ctx, []byte("batch-key-2")); !has {
		t.Fatal("reopened store lost second batch key")
	}
}

func TestFSKVBatchFailureBeforeIndexPublishLeavesOldState(t *testing.T) {
	dir := t.TempDir()
	store, err := fs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(t.Context(), []byte("stable"), []byte("before")); err != nil {
		t.Fatal(err)
	}
	batch := store.Batch()
	_ = batch.Put([]byte("first"), []byte("one"))
	_ = batch.Put([]byte("second"), []byte("two"))
	ctx := &cancelAfterChecks{cancelAt: 3}
	if err := batch.Commit(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit error = %v, want context cancellation", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := fs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got, err := reopened.Get(t.Context(), []byte("stable")); err != nil || string(got) != "before" {
		t.Fatalf("stable value = %q, %v", got, err)
	}
	for _, key := range [][]byte{[]byte("first"), []byte("second")} {
		if has, err := reopened.Has(t.Context(), key); err != nil || has {
			t.Fatalf("failed batch key %q visible=%v err=%v", key, has, err)
		}
	}
	objects, err := os.ReadDir(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 {
		t.Fatalf("objects after reopen cleanup = %d, want only the stable value", len(objects))
	}
}

func TestFSKVUsesImmutableObjectsAndAtomicIndex(t *testing.T) {
	dir, err := os.MkdirTemp("", "malt-fs-test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(dir)

	kv, err := fs.New(dir)
	if err != nil {
		t.Fatalf("Failed to create fs kv: %v", err)
	}
	defer kv.Close()

	ctx := context.Background()

	// Put keys that used to create independent mutable shard files.
	keys := [][]byte{
		[]byte{0xab, 0xcd}, // hex: "abcd" -> subdir "ab"
		[]byte{0x12, 0x34}, // hex: "1234" -> subdir "12"
		[]byte{0xff, 0x00}, // hex: "ff00" -> subdir "ff"
	}

	for _, key := range keys {
		err = kv.Put(ctx, key, []byte("value"))
		if err != nil {
			t.Fatalf("Put failed: %v", err)
		}
	}

	if _, err := os.Stat(filepath.Join(dir, "INDEX.json")); err != nil {
		t.Fatalf("atomic index is missing: %v", err)
	}
	objects, err := os.ReadDir(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 {
		t.Fatalf("immutable object count = %d, want one content-addressed value object", len(objects))
	}
}

func TestFSKVObjectNamesCannotCollideAcrossKeyValueBoundaries(t *testing.T) {
	store, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	entries := []struct {
		key   []byte
		value []byte
	}{
		{key: []byte("a"), value: []byte("\x00b")},
		{key: []byte("a\x00"), value: []byte("b")},
	}
	for _, entry := range entries {
		if err := store.Put(t.Context(), entry.key, entry.value); err != nil {
			t.Fatalf("Put(%q) failed: %v", entry.key, err)
		}
	}
	for _, entry := range entries {
		got, err := store.Get(t.Context(), entry.key)
		if err != nil || string(got) != string(entry.value) {
			t.Fatalf("Get(%q) = %q, %v; want %q", entry.key, got, err, entry.value)
		}
	}
}

func TestFSKVReclaimsObjectsAfterDurableOverwriteAndDelete(t *testing.T) {
	dir := t.TempDir()
	store, err := fs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	key := []byte("key")
	if err := store.Put(t.Context(), key, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(t.Context(), key, []byte("second")); err != nil {
		t.Fatal(err)
	}
	objects, err := os.ReadDir(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 {
		t.Fatalf("objects after overwrite = %d, want 1", len(objects))
	}
	if err := store.Delete(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	objects, err = os.ReadDir(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 0 {
		t.Fatalf("objects after delete = %d, want 0", len(objects))
	}
}

func TestFSKVRefusesConcurrentOpenOfSameRoot(t *testing.T) {
	dir := t.TempDir()
	first, err := fs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.New(dir); err == nil {
		t.Fatal("second open unexpectedly acquired the same filesystem KV root")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := fs.New(dir)
	if err != nil {
		t.Fatalf("reopen after Close failed: %v", err)
	}
	defer reopened.Close()
}

func TestFSKVRejectsSymlinkedObjectsDirectoryWithoutTouchingTarget(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	victim := filepath.Join(external, "must-survive")
	if err := os.WriteFile(victim, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(root, "objects")); err != nil {
		t.Skipf("symlink creation is unavailable: %v", err)
	}
	if store, err := fs.New(root); err == nil {
		_ = store.Close()
		t.Fatal("New accepted a symlinked objects directory")
	}
	got, err := os.ReadFile(victim)
	if err != nil || string(got) != "outside" {
		t.Fatalf("external target was modified: %q, %v", got, err)
	}
}

func TestFSKVRejectsSymlinkedLockWithoutCreatingExternalTarget(t *testing.T) {
	root := t.TempDir()
	externalTarget := filepath.Join(t.TempDir(), "must-not-be-created")
	if err := os.Symlink(externalTarget, filepath.Join(root, ".LOCK")); err != nil {
		t.Skipf("symlink creation is unavailable: %v", err)
	}
	if store, err := fs.New(root); err == nil {
		_ = store.Close()
		t.Fatal("New accepted a symlinked lock file")
	}
	if _, err := os.Lstat(externalTarget); !os.IsNotExist(err) {
		t.Fatalf("external lock target was created: %v", err)
	}
}

func TestFSKVRejectsRuntimeObjectsDirectoryReplacement(t *testing.T) {
	root := t.TempDir()
	store, err := fs.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Put(t.Context(), []byte("stable"), []byte("inside")); err != nil {
		t.Fatal(err)
	}

	external := t.TempDir()
	victim := filepath.Join(external, "must-survive")
	if err := os.WriteFile(victim, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "objects"), filepath.Join(root, "objects-original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(root, "objects")); err != nil {
		t.Skipf("symlink creation is unavailable: %v", err)
	}
	if err := store.Put(t.Context(), []byte("new"), []byte("value")); err == nil {
		t.Fatal("Put accepted a replaced objects directory")
	}
	got, err := os.ReadFile(victim)
	if err != nil || string(got) != "outside" {
		t.Fatalf("external target was modified: %q, %v", got, err)
	}
}

func TestFSKVRejectsSymlinkedObjectRead(t *testing.T) {
	root := t.TempDir()
	store, err := fs.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key := []byte("key")
	if err := store.Put(t.Context(), key, []byte("inside")); err != nil {
		t.Fatal(err)
	}
	objects, err := os.ReadDir(filepath.Join(root, "objects"))
	if err != nil || len(objects) != 1 {
		t.Fatalf("objects = %d, %v", len(objects), err)
	}
	objectPath := filepath.Join(root, "objects", objects[0].Name())
	if err := os.Remove(objectPath); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(external, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, objectPath); err != nil {
		t.Skipf("symlink creation is unavailable: %v", err)
	}
	if got, err := store.Get(t.Context(), key); err == nil {
		t.Fatalf("Get followed an object symlink and returned %q", got)
	}
}

type cancelAfterChecks struct {
	checks   int
	cancelAt int
}

func (*cancelAfterChecks) Deadline() (time.Time, bool) { return time.Time{}, false }
func (*cancelAfterChecks) Done() <-chan struct{}       { return nil }
func (c *cancelAfterChecks) Err() error {
	c.checks++
	if c.checks >= c.cancelAt {
		return context.Canceled
	}
	return nil
}
func (*cancelAfterChecks) Value(any) any { return nil }
