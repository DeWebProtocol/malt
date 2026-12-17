package fs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMissingGenerationalHeadPreservesRecords(t *testing.T) {
	for _, dataDir := range []string{objectsDir, generationsDir} {
		t.Run(dataDir, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, dataDir), 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, dataDir, "retained")
			if err := os.WriteFile(path, []byte("record"), 0600); err != nil {
				t.Fatal(err)
			}
			if store, err := NewGenerational(dir); err == nil {
				_ = store.Close()
				t.Fatal("opened a nonempty store without HEAD")
			} else if !strings.Contains(err.Error(), "missing "+headFile) {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, headFile)); !os.IsNotExist(err) {
				t.Fatalf("expected missing HEAD to stay missing: %v", err)
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != "record" {
				t.Fatalf("changed existing data: %q, %v", body, err)
			}
		})
	}
}

func TestCommitKeepsMemoryInSyncWhenIndexRenamePrecedesSyncFailure(t *testing.T) {
	dir := t.TempDir()
	store, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(t.Context(), []byte("key"), []byte("old")); err != nil {
		t.Fatal(err)
	}

	wantErr := errors.New("injected directory sync failure")
	store.syncDirectory = func(root *os.Root) error {
		if root == store.rootFS {
			return wantErr
		}
		return syncDirectory(root)
	}
	err = store.Put(t.Context(), []byte("key"), []byte("published"))
	if !errors.Is(err, wantErr) || !strings.Contains(err.Error(), "was published") {
		t.Fatalf("Put error = %v, want published-but-unsynced error", err)
	}
	got, err := store.Get(t.Context(), []byte("key"))
	if err != nil || string(got) != "published" {
		t.Fatalf("in-memory Get after published index = %q, %v", got, err)
	}
	objects, err := os.ReadDir(filepath.Join(dir, objectsDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 2 {
		t.Fatalf("objects after uncertain index sync = %d, want both generations retained", len(objects))
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err = reopened.Get(t.Context(), []byte("key"))
	if err != nil || string(got) != "published" {
		t.Fatalf("reopened Get after published index = %q, %v", got, err)
	}
	objects, err = os.ReadDir(filepath.Join(dir, objectsDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 {
		t.Fatalf("objects after reopen cleanup = %d, want 1", len(objects))
	}
}

func TestOpenSkipsCleanupUntilVisibleIndexIsDurable(t *testing.T) {
	dir := t.TempDir()
	store, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(t.Context(), []byte("key"), []byte("old")); err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("injected root sync failure")
	store.syncDirectory = func(root *os.Root) error {
		if root == store.rootFS {
			return wantErr
		}
		return syncDirectory(root)
	}
	if err := store.Put(t.Context(), []byte("key"), []byte("new")); !errors.Is(err, wantErr) {
		t.Fatalf("Put error = %v, want root sync failure", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := newWithDirectorySync(dir, func(*os.Root) error {
		return wantErr
	})
	if err != nil {
		t.Fatal(err)
	}
	objects, err := os.ReadDir(filepath.Join(dir, objectsDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 2 {
		t.Fatalf("objects after reopen with failed root sync = %d, want both generations", len(objects))
	}
	if err := reopened.ConfirmDurable(t.Context()); !errors.Is(err, wantErr) {
		t.Fatalf("reopened uncertain index confirmed: %v", err)
	}
	reopened.syncDirectory = syncDirectory
	if err := reopened.ConfirmDurable(t.Context()); err != nil {
		t.Fatal(err)
	}
	reopened.syncDirectory = func(*os.Root) error { return wantErr }
	if err := reopened.ConfirmDurable(t.Context()); err != nil {
		t.Fatal("durable index synced again", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	durable, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer durable.Close()
	objects, err = os.ReadDir(filepath.Join(dir, objectsDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 {
		t.Fatalf("objects after durable reopen cleanup = %d, want 1", len(objects))
	}
}

func TestRetrySyncsExistingObjectBeforePublishingIndex(t *testing.T) {
	dir := t.TempDir()
	store, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	wantErr := errors.New("injected objects sync failure")
	store.syncDirectory = func(root *os.Root) error {
		if root == store.objectsFS {
			return wantErr
		}
		return syncDirectory(root)
	}
	key := []byte("key")
	value := []byte("value")
	if err := store.Put(t.Context(), key, value); !errors.Is(err, wantErr) {
		t.Fatalf("first Put error = %v, want objects sync failure", err)
	}
	if err := store.Put(t.Context(), key, value); !errors.Is(err, wantErr) {
		t.Fatalf("retry Put error = %v, want existing-object sync failure", err)
	}
	if has, err := store.Has(t.Context(), key); err != nil || has {
		t.Fatalf("key visible after failed object sync retry = %v, %v", has, err)
	}

	store.syncDirectory = syncDirectory
	if err := store.Put(t.Context(), key, value); err != nil {
		t.Fatalf("Put after durable object sync failed: %v", err)
	}
	got, err := store.Get(t.Context(), key)
	if err != nil || string(got) != string(value) {
		t.Fatalf("Get after durable retry = %q, %v", got, err)
	}
}

func TestGenerationalCloseRetainsPriorStateWhenHeadSyncIsUncertain(t *testing.T) {
	dir := t.TempDir()
	store, err := NewGenerational(dir)
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("key")
	if err := store.Put(t.Context(), key, []byte("old")); err != nil {
		t.Fatal(err)
	}

	wantErr := errors.New("injected HEAD directory sync failure")
	store.syncDirectory = func(root *os.Root) error {
		if root == store.rootFS {
			return wantErr
		}
		return syncDirectory(root)
	}
	if err := store.Put(t.Context(), key, []byte("new")); !errors.Is(err, wantErr) || !strings.Contains(err.Error(), "head was published") {
		t.Fatalf("Put error = %v, want published-but-unsynced HEAD error", err)
	}
	if err := store.ConfirmDurable(t.Context()); !errors.Is(err, wantErr) {
		t.Fatal("uncertain generation confirmed", err)
	}
	if err := store.Close(); !errors.Is(err, wantErr) {
		t.Fatalf("Close error = %v, want HEAD sync failure", err)
	}
	objects, err := os.ReadDir(filepath.Join(dir, objectsDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 2 {
		t.Fatalf("objects after uncertain HEAD close = %d, want both generations retained", len(objects))
	}

	// Model the permitted crash outcome in which the unsynced HEAD rename is
	// lost. Recovery through the preceding generation must still be complete.
	if err := os.WriteFile(filepath.Join(dir, headFile), []byte(`{"version":1,"generation":1}`), indexMode); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewGenerational(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.Get(t.Context(), key)
	if err != nil || string(got) != "old" {
		t.Fatalf("reopened prior generation = %q, %v", got, err)
	}
}
