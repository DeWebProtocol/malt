package badger

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/storage/kv"
	badgerdb "github.com/dgraph-io/badger/v4"
)

func largeBatch(t *testing.T, store *KV, fill byte) kvstore.Batch {
	t.Helper()
	batch := store.Batch()
	if err := batch.Delete([]byte("sentinel")); err != nil {
		t.Fatal(err)
	}
	value := bytes.Repeat([]byte{fill}, 512<<10)
	for i := range 32 {
		if err := batch.Put([]byte(fmt.Sprintf("row/%02d", i)), value); err != nil {
			t.Fatal(err)
		}
	}
	return batch
}

func seedBatchState(t *testing.T, store *KV) {
	t.Helper()
	for key, value := range map[string]string{"sentinel": "retained", "row/00": "old", "row/01": ""} {
		if err := store.Put(t.Context(), []byte(key), []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
}

func assertOldBatchState(t *testing.T, store *KV) {
	t.Helper()
	for key, want := range map[string]string{"sentinel": "retained", "row/00": "old", "row/01": ""} {
		got, err := store.Get(t.Context(), []byte(key))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v; want old %q", key, got, err, want)
		}
	}
	for i := 2; i < 32; i++ {
		key := []byte(fmt.Sprintf("row/%02d", i))
		if _, err := store.Get(t.Context(), key); !errors.Is(err, kvstore.ErrNotFound) {
			t.Fatalf("partial row %s: %v", key, err)
		}
	}
}

func TestLargeBatchFailureRestoresBeforeImages(t *testing.T) {
	for _, inMemory := range []bool{false, true} {
		for _, cancel := range []bool{false, true} {
			t.Run(fmt.Sprintf("memory=%v/cancel=%v", inMemory, cancel), func(t *testing.T) {
				path := t.TempDir()
				store, err := New(WithPath(path), WithInMemory(inMemory))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				seedBatchState(t, store)
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				injected := errors.New("injected chunk failure")
				want := injected
				if cancel {
					want = context.Canceled
				}
				chunks := 0
				store.afterChunk = func(int) error {
					chunks++
					if cancel {
						stop()
						return nil
					}
					return injected
				}
				batch := largeBatch(t, store, 'n')
				// A duplicate after the first physical chunk must restore the
				// original value, not a value from an intermediate chunk.
				if err := batch.Put([]byte("row/00"), []byte("last")); err != nil {
					t.Fatal(err)
				}
				if err := batch.Commit(ctx); !errors.Is(err, want) {
					t.Fatalf("commit = %v, want %v", err, want)
				}
				if chunks != 1 {
					t.Fatalf("fault did not run after a durable chunk: %d", chunks)
				}
				assertOldBatchState(t, store)
				store.afterChunk = nil
				if !inMemory {
					if err := store.Close(); err != nil {
						t.Fatal(err)
					}
					store, err = New(WithPath(path))
					if err != nil {
						t.Fatal(err)
					}
					assertOldBatchState(t, store)
				}
				if err := largeBatch(t, store, 'r').Commit(t.Context()); err != nil {
					t.Fatalf("retry after rollback: %v", err)
				}
			})
		}
	}
}

func TestLargeBatchValidatesLateInvalidEntryBeforeWriting(t *testing.T) {
	store, err := New(WithPath(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedBatchState(t, store)
	store.afterChunk = func(int) error { t.Fatal("invalid batch wrote a chunk"); return nil }
	batch := largeBatch(t, store, 'n')
	if err := batch.Put([]byte("!badger!invalid"), nil); err != nil {
		t.Fatal(err)
	}
	if err := batch.Commit(t.Context()); !errors.Is(err, badgerdb.ErrInvalidKey) {
		t.Fatalf("commit = %v", err)
	}
	assertOldBatchState(t, store)
}

func TestLargeBatchHandlesEntryCountLimit(t *testing.T) {
	store, err := New(WithInMemory(true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	batch := store.Batch()
	count := int(store.db.MaxBatchCount()) + 10
	for i := range count {
		if err := batch.Put([]byte(fmt.Sprintf("k%08d", i)), []byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	chunks := 0
	store.afterChunk = func(int) error { chunks++; return nil }
	if err := batch.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if chunks < 2 {
		t.Fatalf("entry-count limit did not split batch: %d", chunks)
	}
	it := store.NewIterator(t.Context(), nil, nil)
	defer it.Close()
	got := 0
	for it.Next() {
		got++
	}
	if got != count || it.Err() != nil {
		t.Fatalf("rows=%d, want=%d, err=%v", got, count, it.Err())
	}
}

func TestLargeBatchRollbackSpansMultipleTransactions(t *testing.T) {
	store, err := New(WithPath(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := largeBatch(t, store, 'o').Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("fail after last data chunk")
	chunks := 0
	store.afterChunk = func(chunk int) error {
		chunks++
		if chunk == 1 {
			return injected
		}
		return nil
	}
	if err := largeBatch(t, store, 'n').Commit(t.Context()); !errors.Is(err, injected) {
		t.Fatal(err)
	}
	if chunks != 2 {
		t.Fatalf("chunks=%d", chunks)
	}
	for i := range 32 {
		v, err := store.Get(t.Context(), []byte(fmt.Sprintf("row/%02d", i)))
		if err != nil || !bytes.Equal(v, bytes.Repeat([]byte{'o'}, 512<<10)) {
			t.Fatalf("before-image %d: len=%d, %v", i, len(v), err)
		}
	}
}

func TestLargeBatchKeepsOldIteratorAndBlocksNewReaders(t *testing.T) {
	store, err := New(WithPath(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedBatchState(t, store)
	old := store.NewIterator(t.Context(), nil, nil)
	defer old.Close()
	entered, resume := make(chan struct{}), make(chan struct{})
	store.afterChunk = func(chunk int) error {
		if chunk == 0 {
			close(entered)
			<-resume
		}
		return nil
	}
	batch := largeBatch(t, store, 'n')
	commit := make(chan error, 1)
	go func() { commit <- batch.Commit(t.Context()) }()
	<-entered
	checks := []func() error{
		func() error {
			v, err := store.Get(t.Context(), []byte("row/31"))
			if err != nil || len(v) != 512<<10 {
				return fmt.Errorf("get: len=%d, %v", len(v), err)
			}
			return nil
		},
		func() error {
			v, err := store.BatchGet(t.Context(), [][]byte{[]byte("row/00"), []byte("row/31")})
			if err != nil || len(v) != 2 {
				return fmt.Errorf("batch get: len=%d, %v", len(v), err)
			}
			return nil
		},
		func() error {
			has, err := store.Has(t.Context(), []byte("sentinel"))
			if err != nil || has {
				return fmt.Errorf("has sentinel: %v, %v", has, err)
			}
			return nil
		},
		func() error {
			it := store.NewIterator(t.Context(), nil, nil)
			defer it.Close()
			count := 0
			for it.Next() {
				count++
			}
			if count != 32 || it.Err() != nil {
				return fmt.Errorf("iterator: count=%d, %v", count, it.Err())
			}
			return nil
		},
	}
	started, results := make(chan struct{}, len(checks)), make(chan error, len(checks))
	for _, check := range checks {
		go func() { started <- struct{}{}; results <- check() }()
	}
	for range checks {
		<-started
	}
	select {
	case err := <-results:
		close(resume)
		<-commit
		t.Fatalf("reader crossed an incomplete batch: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	// An already-open iterator retains Badger's original MVCC snapshot and
	// can safely finish while new readers wait for the logical commit.
	previous := map[string]string{}
	for old.Next() {
		previous[string(old.Key())] = string(old.Value())
	}
	oldErr := old.Err()
	close(resume)
	if err := <-commit; err != nil {
		t.Fatal(err)
	}
	if oldErr != nil || len(previous) != 3 || previous["row/00"] != "old" || previous["sentinel"] != "retained" {
		t.Fatalf("old snapshot changed: %v, %v", previous, oldErr)
	}
	for range checks {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}

func TestLargeBatchCrashRecovery(t *testing.T) {
	for _, phase := range []string{"first-chunk", "last-chunk", "published", "rollback-retired"} {
		t.Run(phase, func(t *testing.T) {
			path := t.TempDir()
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(executable, "-test.run=^TestLargeBatchCrashHelper$")
			cmd.Env = append(os.Environ(), "MALT_BADGER_CRASH_DIR="+path, "MALT_BADGER_CRASH_PHASE="+phase)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 23 {
				t.Fatalf("child: %v\n%s", err, output)
			}
			store, err := New(WithPath(path))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if phase == "published" {
				if _, err := store.Get(t.Context(), []byte("sentinel")); !errors.Is(err, kvstore.ErrNotFound) {
					t.Fatal(err)
				}
				for i := range 32 {
					got, err := store.Get(t.Context(), []byte(fmt.Sprintf("row/%02d", i)))
					if err != nil || !bytes.Equal(got, bytes.Repeat([]byte{'n'}, 512<<10)) {
						t.Fatalf("new row %d: len=%d, %v", i, len(got), err)
					}
				}
			} else {
				assertOldBatchState(t, store)
			}
			for _, name := range []string{journalPending, journalCommitted, journalTemporary} {
				if _, err := os.Stat(filepath.Join(path, name)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("journal cleanup %s: %v", name, err)
				}
			}
		})
	}
}

func TestLargeBatchCrashHelper(t *testing.T) {
	path, phase := os.Getenv("MALT_BADGER_CRASH_DIR"), os.Getenv("MALT_BADGER_CRASH_PHASE")
	if path == "" {
		t.Skip("subprocess helper")
	}
	store, err := New(WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	seedBatchState(t, store)
	store.afterChunk = func(chunk int) error {
		if (phase == "first-chunk" && chunk == 0) || (phase == "last-chunk" && chunk == 1) {
			os.Exit(23)
		}
		if phase == "rollback-retired" {
			return errors.New("force rollback before process exit")
		}
		return nil
	}
	store.afterRetire = func() {
		if phase == "rollback-retired" {
			os.Exit(23)
		}
	}
	store.afterPublish = func() {
		if phase == "published" {
			os.Exit(23)
		}
	}
	if err := largeBatch(t, store, 'n').Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Fatal("crash boundary was not reached")
}

func TestLargeBatchRecoveryFailureClosesReadAndWriteAccess(t *testing.T) {
	path := t.TempDir()
	store, err := New(WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	seedBatchState(t, store)
	store.afterChunk = func(int) error {
		if err := os.WriteFile(store.journalPath(journalPending), []byte("truncated"), 0600); err != nil {
			t.Fatal(err)
		}
		return errors.New("injected chunk failure with unrecoverable journal")
	}
	if err := largeBatch(t, store, 'n').Commit(t.Context()); err == nil {
		t.Fatal("expected rollback failure")
	}
	if _, err := store.Get(t.Context(), []byte("sentinel")); err == nil {
		t.Fatal("Get allowed after failed rollback")
	}
	if _, err := store.BatchGet(t.Context(), nil); err == nil {
		t.Fatal("BatchGet allowed after failed rollback")
	}
	if _, err := store.Has(t.Context(), []byte("sentinel")); err == nil {
		t.Fatal("Has allowed after failed rollback")
	}
	it := store.NewIterator(t.Context(), nil, nil)
	if it.Next() || it.Err() == nil || it.Key() != nil || it.Value() != nil {
		t.Fatal("iterator allowed after failed rollback")
	}
	it.Close()
	if err := store.Put(t.Context(), []byte("x"), nil); err == nil {
		t.Fatal("Put allowed after failed rollback")
	}
	if err := store.Delete(t.Context(), []byte("x")); err == nil {
		t.Fatal("Delete allowed after failed rollback")
	}
	if err := store.Batch().Commit(t.Context()); err == nil {
		t.Fatal("Batch allowed after failed rollback")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if reopened, err := New(WithPath(path)); err == nil {
		reopened.Close()
		t.Fatal("reopened corrupt pending journal")
	}
}
