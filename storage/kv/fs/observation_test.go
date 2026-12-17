package fs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func observedStore(t *testing.T, mode persistenceMode) (*KV, string, *[]RecordWrite) {
	t.Helper()
	dir := t.TempDir()
	var events []RecordWrite
	store, err := newWithModeAndObserver(dir, func(*os.Root) error { return nil }, mode, func(event RecordWrite) {
		events = append(events, event)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	events = nil // Open/recovery observations have a separate phase.
	return store, dir, &events
}

func assertPersistedRecord(t *testing.T, dir string, event RecordWrite) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(event.Path)))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(body)
	if event.SerializedBytes != uint64(len(body)) || event.SHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("observation did not match persisted body: %+v", event)
	}
	if event.Err != nil || !event.Published || !event.DirectorySynced {
		t.Fatalf("incomplete successful publication: %+v", event)
	}
	if event.Reused {
		if event.WrittenBytes != 0 || event.FileSynced {
			t.Fatalf("reuse counted as a file write: %+v", event)
		}
	} else if event.WrittenBytes != uint64(len(body)) || !event.FileSynced {
		t.Fatalf("successful write did not count complete body: %+v", event)
	}
}

func TestRecordObservationMatchesSerializedBodiesAndDedup(t *testing.T) {
	for _, mode := range []persistenceMode{atomicSnapshotMode, incrementalGenerationMode} {
		t.Run(map[persistenceMode]string{atomicSnapshotMode: "snapshot", incrementalGenerationMode: "generation"}[mode], func(t *testing.T) {
			store, dir, events := observedStore(t, mode)
			value := []byte("shared full serialized value")
			batch := store.Batch()
			for _, key := range []string{"first-key", "second-key"} {
				if err := batch.Put([]byte(key), value); err != nil {
					t.Fatal(err)
				}
			}
			if err := batch.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			wantRecords := 3
			if mode == incrementalGenerationMode {
				wantRecords = 4
			}
			if len(*events) != wantRecords {
				t.Fatalf("events = %d, want %d", len(*events), wantRecords)
			}
			if (*events)[0].Class != ObjectRecord || (*events)[0].Reused || !(*events)[1].Reused {
				t.Fatalf("shared object was not written exactly once: %+v", *events)
			}
			var actual uint64
			for _, event := range *events {
				assertPersistedRecord(t, dir, event)
				actual += event.WrittenBytes
			}
			if actual <= uint64(len(value)) {
				t.Fatal("actual index/HEAD serialization was omitted")
			}
			last := (*events)[len(*events)-1]
			if mode == incrementalGenerationMode {
				if last.Class != HeadRecord || (*events)[2].Class != GenerationRecord {
					t.Fatalf("missing generation/HEAD classes: %+v", *events)
				}
			} else if last.Class != IndexRecord {
				t.Fatalf("missing snapshot index: %+v", last)
			}
			// Rewriting a logical key with identical bytes reuses the value but
			// actually serializes another index generation and HEAD.
			*events = nil
			if err := store.Put(t.Context(), []byte("first-key"), value); err != nil {
				t.Fatal(err)
			}
			if len(*events) != wantRecords-1 || !(*events)[0].Reused {
				t.Fatalf("same-value retry events: %+v", *events)
			}
			for _, event := range *events {
				assertPersistedRecord(t, dir, event)
			}
		})
	}
}

func TestGenerationalObservationCountsOnlyCoalescedBatchWrites(t *testing.T) {
	store, dir, events := observedStore(t, incrementalGenerationMode)
	batch := store.Batch()
	for _, value := range []string{"discarded intermediate staging", "final value"} {
		if err := batch.Put([]byte("key"), []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	if err := batch.Put([]byte("deleted"), []byte("never persisted")); err != nil {
		t.Fatal(err)
	}
	if err := batch.Delete([]byte("deleted")); err != nil {
		t.Fatal(err)
	}
	if len(*events) != 0 {
		t.Fatal("staging was counted as serialization")
	}
	if err := batch.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(*events) != 3 || (*events)[0].WrittenBytes != uint64(len("final value")) {
		t.Fatalf("unpersisted staged values were counted: %+v", *events)
	}
	for _, event := range *events {
		assertPersistedRecord(t, dir, event)
	}
	objects, err := os.ReadDir(filepath.Join(dir, objectsDir))
	if err != nil || len(objects) != 1 {
		t.Fatalf("objects = %v, %v", objects, err)
	}
}

func TestObservationPreservesWrittenBytesBeforePublicationFailure(t *testing.T) {
	for _, failClass := range []RecordClass{ObjectRecord, GenerationRecord, HeadRecord} {
		t.Run(string(failClass), func(t *testing.T) {
			store, dir, events := observedStore(t, incrementalGenerationMode)
			wantErr := errors.New("injected directory sync failure")
			store.syncDirectory = func(root *os.Root) error {
				if (failClass == ObjectRecord && root == store.objectsFS) ||
					(failClass == GenerationRecord && root == store.generationsFS) ||
					(failClass == HeadRecord && root == store.rootFS) {
					return wantErr
				}
				return nil
			}
			value := []byte("written despite later failed publication")
			if err := store.Put(t.Context(), []byte("key"), value); !errors.Is(err, wantErr) {
				t.Fatalf("Put error = %v", err)
			}
			failed := (*events)[len(*events)-1]
			if failed.Class != failClass || !errors.Is(failed.Err, wantErr) || failed.WrittenBytes != failed.SerializedBytes || !failed.FileSynced || !failed.Published || failed.DirectorySynced {
				t.Fatalf("failure erased bytes or overstated durability: %+v", failed)
			}
			body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(failed.Path)))
			if err != nil || uint64(len(body)) != failed.WrittenBytes {
				t.Fatalf("written body = %d, %v", len(body), err)
			}
			// A retry must not count the already-published object twice.
			*events = nil
			store.syncDirectory = func(*os.Root) error { return nil }
			if err := store.Put(t.Context(), []byte("key"), value); err != nil {
				t.Fatal(err)
			}
			if !(*events)[0].Reused || (*events)[0].WrittenBytes != 0 {
				t.Fatalf("retry counted an existing object: %+v", *events)
			}
			got, err := store.Get(t.Context(), []byte("key"))
			if err != nil || !bytes.Equal(got, value) {
				t.Fatalf("readback after retry = %q, %v", got, err)
			}
		})
	}
}

func TestObservationCountsDiscardedTemporaryBodyOnRenameFailure(t *testing.T) {
	store, dir, events := observedStore(t, atomicSnapshotMode)
	if err := os.Remove(filepath.Join(dir, indexFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, indexFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(t.Context(), []byte("key"), []byte("value")); err == nil {
		t.Fatal("rename onto directory unexpectedly succeeded")
	}
	if len(*events) != 2 {
		t.Fatalf("failed commit observations: %+v", *events)
	}
	failed := (*events)[1]
	if failed.Err == nil || failed.WrittenBytes == 0 || failed.WrittenBytes != failed.SerializedBytes || !failed.FileSynced || failed.Published || failed.DirectorySynced {
		t.Fatalf("temporary-file write was erased after failed rename: %+v", failed)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != indexFile && entry.Name() != objectsDir && entry.Name() != rootLockFile {
			t.Fatalf("failed-write temporary file survived cleanup: %q", entry.Name())
		}
	}
}

func TestStorageInventoryIncludesAuxiliaryIndexSeparately(t *testing.T) {
	store, dir, _ := observedStore(t, incrementalGenerationMode)
	if err := store.Put(t.Context(), []byte("key"), []byte("value")); err != nil {
		t.Fatal(err)
	}
	got, err := store.InventoryStorage()
	if err != nil {
		t.Fatal(err)
	}
	var primaryBytes, primaryFiles uint64
	err = filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		primaryBytes += uint64(info.Size())
		primaryFiles++
		return nil
	})
	if err != nil || got.PrimaryBytes != primaryBytes || got.PrimaryFiles != primaryFiles || got.AuxiliaryBytes == 0 || got.AuxiliaryFiles == 0 {
		t.Fatalf("storage inventory = %+v, primary = %d/%d, %v", got, primaryBytes, primaryFiles, err)
	}
}
