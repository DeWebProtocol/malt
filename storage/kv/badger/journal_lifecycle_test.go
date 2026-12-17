package badger

import (
	"bytes"
	"errors"
	"os"
	"testing"
)

// Exercise the disk-backed journal and a later ordinary write. In particular,
// directory Sync on Windows used to fail preparation and poison the whole KV.
func TestLargeBatchJournalKeepsStoreAvailable(t *testing.T) {
	path := t.TempDir()
	store, err := New(WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedBatchState(t, store)
	if err := largeBatch(t, store, 'n').Commit(t.Context()); err != nil {
		t.Fatalf("commit disk-backed large batch: %v", err)
	}
	if err := store.Put(t.Context(), []byte("later"), []byte("acknowledged")); err != nil {
		t.Fatalf("ordinary write after large batch: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	store = reopened
	if got, err := store.Get(t.Context(), []byte("later")); err != nil || string(got) != "acknowledged" {
		t.Fatalf("ordinary write after reopen: %q, %v", got, err)
	}
	if got, err := store.Get(t.Context(), []byte("row/31")); err != nil || !bytes.Equal(got, bytes.Repeat([]byte{'n'}, 512<<10)) {
		t.Fatalf("large batch after reopen: len=%d, %v", len(got), err)
	}
}

// A completed journal may survive best-effort cleanup. It belongs to an older
// batch and must not prevent rolling back a newer pending journal.
func TestRecoveryPrefersPendingJournalOverCompletedCleanup(t *testing.T) {
	path := t.TempDir()
	store, err := New(WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedBatchState(t, store)
	before := store.db.NewTransaction(false)
	err = store.writeJournal(t.Context(), before, []badgerBatchOp{{key: []byte("row/00"), value: []byte("partial")}})
	before.Discard()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.journalPath(journalCommitted), []byte("older completed journal"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.commitOperations(t.Context(), []badgerBatchOp{{key: []byte("row/00"), value: []byte("partial")}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(WithPath(path))
	if err != nil {
		t.Fatalf("recover pending journal with stale completed cleanup: %v", err)
	}
	store = reopened
	assertOldBatchState(t, store)
	for _, name := range []string{journalPending, journalCommitted, journalTemporary} {
		if _, err := os.Stat(store.journalPath(name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("journal cleanup %s: %v", name, err)
		}
	}
}

func TestRetiredRollbackJournalCannotUndoLaterWrites(t *testing.T) {
	path := t.TempDir()
	store, err := New(WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedBatchState(t, store)
	injected := errors.New("roll back the first physical chunk")
	store.afterChunk = func(int) error { return injected }
	var retired []byte
	store.afterRetire = func() {
		if _, err := os.Stat(store.journalPath(journalPending)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retired rollback still has a pending journal: %v", err)
		}
		var err error
		retired, err = os.ReadFile(store.journalPath(journalCommitted))
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := largeBatch(t, store, 'n').Commit(t.Context()); !errors.Is(err, injected) {
		t.Fatalf("rollback error = %v", err)
	}
	if len(retired) == 0 {
		t.Fatal("rollback removed the journal without durably retiring it")
	}
	assertOldBatchState(t, store)
	if err := store.Put(t.Context(), []byte("row/00"), []byte("later acknowledged write")); err != nil {
		t.Fatal(err)
	}
	// Model a completed sidecar whose cleanup deletion was not durable.
	if err := os.WriteFile(store.journalPath(journalCommitted), retired, 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	store = reopened
	if got, err := store.Get(t.Context(), []byte("row/00")); err != nil || string(got) != "later acknowledged write" {
		t.Fatalf("retired rollback replayed over later write: %q, %v", got, err)
	}
}
