package fs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerationalFSKVUsesExternalBoundedDiskIndex(t *testing.T) {
	root := t.TempDir()
	store, err := NewGenerational(root)
	if err != nil {
		t.Fatal(err)
	}
	if store.index != nil {
		t.Fatal("generational FSKV retained the primary key index in a Go map")
	}
	if store.generationalIndex == nil || store.generationalIndex.db == nil {
		t.Fatal("generational FSKV did not open its bounded disk index")
	}
	indexDirectory := store.generationalIndex.directory
	if filepath.Dir(indexDirectory) != filepath.Clean(os.TempDir()) || !strings.HasPrefix(filepath.Base(indexDirectory), generationalIndexDirectoryPrefix) {
		t.Fatalf("generational index directory = %q", indexDirectory)
	}
	if filepath.Clean(indexDirectory) == filepath.Clean(root) {
		t.Fatal("generational lookup index polluted the measured FSKV root")
	}

	for generation := 0; generation < 64; generation++ {
		batch := store.Batch()
		for item := 0; item < 32; item++ {
			key := []byte(fmt.Sprintf("root-%04d/slot-%04d", generation, item))
			if err := batch.Put(key, []byte(fmt.Sprintf("value-%04d", item))); err != nil {
				t.Fatal(err)
			}
		}
		if err := batch.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if store.index != nil {
		t.Fatal("generational FSKV populated the in-memory primary index after writes")
	}
	for _, key := range [][]byte{[]byte("root-0000/slot-0000"), []byte("root-0063/slot-0031")} {
		if got, err := store.Get(t.Context(), key); err != nil || len(got) == 0 {
			t.Fatalf("Get(%q) = %q, %v", key, got, err)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != headFile && entry.Name() != objectsDir && entry.Name() != generationsDir && entry.Name() != rootLockFile {
			t.Fatalf("bounded lookup index polluted measured root with %q", entry.Name())
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(indexDirectory); !os.IsNotExist(err) {
		t.Fatalf("temporary generational index survived close: %v", err)
	}

	reopened, err := NewGenerational(root)
	if err != nil {
		t.Fatal(err)
	}
	reopenedIndex := reopened.generationalIndex.directory
	if reopenedIndex == indexDirectory {
		t.Fatal("reopen reused a stale auxiliary index")
	}
	if got, err := reopened.Get(t.Context(), []byte("root-0063/slot-0031")); err != nil || len(got) == 0 {
		t.Fatalf("reopened Get = %q, %v", got, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(reopenedIndex); !os.IsNotExist(err) {
		t.Fatalf("rebuilt temporary generational index survived close: %v", err)
	}
}

func TestGenerationalDiskIndexChunksLargeGenerationAndMaintainsReferences(t *testing.T) {
	index, err := openGenerationalDiskIndex()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := index.close(); err != nil {
			t.Error(err)
		}
	})

	shared := filepath.Join(objectsDir, strings.Repeat("a", 64))
	operations := make([]generationOperation, generationalIndexBatchOperations+17)
	for position := range operations {
		operations[position] = generationOperation{
			Key:    fmt.Sprintf("%08x", position),
			Object: shared,
		}
	}
	if err := index.apply(operations); err != nil {
		t.Fatal(err)
	}
	if referenced, err := index.references(filepath.Base(shared)); err != nil || !referenced {
		t.Fatalf("shared object referenced=%t err=%v", referenced, err)
	}
	for _, position := range []int{0, generationalIndexBatchOperations, len(operations) - 1} {
		key, err := hex.DecodeString(operations[position].Key)
		if err != nil {
			t.Fatal(err)
		}
		if object, ok, err := index.lookup(key); err != nil || !ok || object != shared {
			t.Fatalf("lookup(%d) = %q, %t, %v", position, object, ok, err)
		}
	}
	firstKey, err := hex.DecodeString(operations[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	lastKey, err := hex.DecodeString(operations[len(operations)-1].Key)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := index.lookupBatch([][]byte{firstKey, []byte("missing"), lastKey, firstKey})
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 2 || batch[string(firstKey)] != shared || batch[string(lastKey)] != shared {
		t.Fatalf("batch lookup = %#v", batch)
	}
	for position := range operations {
		operations[position].Delete = true
		operations[position].Object = ""
	}
	if err := index.apply(operations); err != nil {
		t.Fatal(err)
	}
	if referenced, err := index.references(filepath.Base(shared)); err != nil || referenced {
		t.Fatalf("deleted shared object referenced=%t err=%v", referenced, err)
	}
}

func TestGenerationalFSKVIndexFailureRequiresReopenWithoutReclamation(t *testing.T) {
	root := t.TempDir()
	store, err := NewGenerational(root)
	if err != nil {
		t.Fatal(err)
	}
	store.generationalIndex.beforeApplyChunk = func(chunk int, _ []generationOperation) error {
		if chunk == 1 {
			return errors.New("injected second-chunk failure")
		}
		return nil
	}
	batch := store.Batch()
	for position := 0; position < generationalIndexBatchOperations+17; position++ {
		value := []byte("first-chunk")
		if position >= generationalIndexBatchOperations {
			value = []byte("second-chunk")
		}
		if err := batch.Put([]byte(fmt.Sprintf("key-%08d", position)), value); err != nil {
			t.Fatal(err)
		}
	}
	if err := batch.Commit(t.Context()); err == nil || !store.recoveryRequired {
		t.Fatalf("commit error=%v recovery-required=%t", err, store.recoveryRequired)
	}
	if _, err := store.Get(t.Context(), []byte("key-00000000")); !errors.Is(err, errGenerationalRecoveryRequired) {
		t.Fatalf("read after partial auxiliary-index apply = %v", err)
	}
	secondDigest := sha256.Sum256([]byte("second-chunk"))
	secondObject := filepath.Join(root, objectsDir, hex.EncodeToString(secondDigest[:]))
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(secondObject); err != nil {
		t.Fatalf("Close reclaimed an object referenced by authoritative HEAD: %v", err)
	}

	reopened, err := NewGenerational(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte("second-chunk")
	got, err := reopened.Get(t.Context(), []byte(fmt.Sprintf("key-%08d", generationalIndexBatchOperations+16)))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("reopened final key = %q, %v", got, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestVisitDirectoryEntriesCoversMultipleBoundedBatches(t *testing.T) {
	rootPath := t.TempDir()
	for index := 0; index < directoryReadBatch*2+17; index++ {
		path := filepath.Join(rootPath, fmt.Sprintf("entry-%04d", index))
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	seen := make(map[string]struct{})
	if err := visitDirectoryEntries(root, func(entry os.DirEntry) error {
		seen[entry.Name()] = struct{}{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != directoryReadBatch*2+17 {
		t.Fatalf("visited %d entries", len(seen))
	}
}
