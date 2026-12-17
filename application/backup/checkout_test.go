package backup

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func prepareCheckoutTest(t *testing.T, e installTransactionEntry) (*installRoot, installTransactionEntry, string) {
	t.Helper()
	p, err := openInstallRoot(e)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.planCheckout(t.Context(), &e); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(t.TempDir(), "transaction.json")
	writeTestTransaction(t, journal, installStatePrepared, e)
	t.Cleanup(func() { _ = p.Close() })
	return p, e, journal
}

func previousFiles(t *testing.T, parent string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(parent, ".malt-previous-*"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("previous files not preserved: %v %v", matches, err)
	}
	return filepath.Join(matches[0], "previous")
}

func TestCheckoutAppliesOnlyChangedPaths(t *testing.T) {
	parent := t.TempDir()
	e := makeInstallEntry(t, parent, "notes", "old", "new", true)
	e.Plain = true
	for _, path := range []string{e.Destination, e.Next} {
		writeTreeValue(t, filepath.Join(path, "sub"), "same")
	}
	writeTreeValue(t, filepath.Join(e.Destination, "removed"), "gone")
	writeTreeValue(t, filepath.Join(e.Next, "added"), "arrived")
	writeTreeValue(t, filepath.Join(e.Destination, "sub", "child"), "old subtree")
	if err := os.WriteFile(filepath.Join(e.Next, "sub", "child"), []byte("file now"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(e.Destination, "sub", "value.txt")
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(parent, "transaction.json")
	if err := (installer{planID: "plan_test"}).installPrepared(t.Context(), journal, []installTransactionEntry{e}); err != nil {
		t.Fatal(err)
	}
	assertPathMissing(t, journal)
	assertPathMissing(t, e.Staging)
	assertTreeValue(t, e.Destination, "new")
	assertTreeValue(t, filepath.Join(e.Destination, "added"), "arrived")
	assertPathMissing(t, filepath.Join(e.Destination, "removed"))
	data, err := os.ReadFile(filepath.Join(e.Destination, "sub", "child"))
	if err != nil || string(data) != "file now" {
		t.Fatalf("directory to file: %q, %v", data, err)
	}
	after, err := os.Stat(file)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("unchanged file was replaced: %v", err)
	}
	previous := previousFiles(t, parent)
	assertTreeValue(t, previous, "old")
	assertTreeValue(t, filepath.Join(previous, "removed"), "gone")
	assertTreeValue(t, filepath.Join(previous, "sub", "child"), "old subtree")
	assertPathMissing(t, filepath.Join(previous, "sub", "value.txt"))
}

func TestCheckoutRejectsLateLocalSave(t *testing.T) {
	e := makeInstallEntry(t, t.TempDir(), "notes", "old", "new", true)
	p, e, journal := prepareCheckoutTest(t, e)
	// Inject a save after the last check but before moving the live file.
	writeTreeValue(t, e.Destination, "user edit")
	if err := p.applyCheckout(t.Context(), e); err == nil {
		t.Fatal("checkout lost an edit after the scan")
	}
	if err := (installer{planID: "plan_test"}).recoverInstallTransaction(journal); err != nil {
		t.Fatal(err)
	}
	assertTreeValue(t, e.Destination, "user edit")
	assertPathMissing(t, journal)
}

func TestCheckoutTracksAuthenticatedFileTimesOnly(t *testing.T) {
	for _, plain := range []bool{false, true} {
		parent := t.TempDir()
		e := makeInstallEntry(t, parent, "notes", "same", "same", true)
		e.Plain = plain
		old, next := time.Unix(1000000000, 0), time.Unix(1100000000, 0)
		file := filepath.Join(e.Destination, "value.txt")
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(e.Next, "value.txt"), next, next); err != nil {
			t.Fatal(err)
		}
		journal := filepath.Join(parent, "transaction.json")
		if err := (installer{planID: "plan_test"}).installPrepared(t.Context(), journal, []installTransactionEntry{e}); err != nil {
			t.Fatal(err)
		}
		want := next
		if plain {
			want = old
		}
		info, err := os.Stat(file)
		if err != nil || !info.ModTime().Equal(want) {
			t.Fatalf("plain=%v, file=%v, error=%v, want %v", plain, info, err, want)
		}
	}
}

func TestCheckoutDoesNotReplaceConcurrentCreation(t *testing.T) {
	e := makeInstallEntry(t, t.TempDir(), "notes", "old", "new", true)
	file := filepath.Join(e.Destination, "created.txt")
	if err := os.WriteFile(filepath.Join(e.Next, "created.txt"), []byte("remote"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, e, journal := prepareCheckoutTest(t, e)
	if err := os.WriteFile(file, []byte("concurrent"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.applyCheckout(t.Context(), e); err == nil {
		t.Fatal("checkout replaced a concurrent creation")
	}
	if err := (installer{planID: "plan_test"}).recoverInstallTransaction(journal); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "concurrent" {
		t.Fatalf("racing file=%q err=%v", data, err)
	}
	assertTreeValue(t, e.Destination, "old")
}

func TestCheckoutPreservesOpenFile(t *testing.T) {
	parent := t.TempDir()
	e := makeInstallEntry(t, parent, "notes", "old", "new", true)
	writer, err := os.OpenFile(filepath.Join(e.Destination, "value.txt"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	journal := filepath.Join(parent, "transaction.json")
	err = (installer{planID: "plan_test"}).installPrepared(t.Context(), journal, []installTransactionEntry{e})
	if _, writeErr := writer.WriteAt([]byte("late write"), 0); writeErr != nil {
		t.Fatal(writeErr)
	}
	if runtime.GOOS == "windows" && err != nil {
		// Sharing flags may refuse the original rename. In that case the
		// original file and its still-writable handle must remain in place.
		assertTreeValue(t, e.Destination, "late write")
		assertPathMissing(t, journal)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	assertTreeValue(t, e.Destination, "new")
	assertTreeValue(t, previousFiles(t, parent), "late write")
}

func TestCheckoutRollbackQuarantinesInterruptedEdits(t *testing.T) {
	parent := t.TempDir()
	e := makeInstallEntry(t, parent, "notes", "old", "new", true)
	writeTreeValue(t, filepath.Join(e.Next, "incoming"), "added")
	writeTreeValue(t, filepath.Join(e.Destination, "deleted"), "removed")
	p, e, journal := prepareCheckoutTest(t, e)
	if err := p.applyCheckout(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	writeTreeValue(t, e.Destination, "new local edit")
	i := installer{planID: "plan_test"}
	var quarantine *RecoveryQuarantineError
	if err := i.recoverInstallTransaction(journal); !errors.As(err, &quarantine) || len(quarantine.Paths) != 1 {
		t.Fatalf("rollback = %v", err)
	}
	assertTreeValue(t, quarantine.Paths[0], "new local edit")
	assertTreeValue(t, e.Destination, "old")
	assertTreeValue(t, filepath.Join(e.Destination, "deleted"), "removed")
	assertPathMissing(t, filepath.Join(e.Destination, "incoming"))
	assertPathMissing(t, journal)
	if err := i.recoverInstallTransaction(journal); err != nil {
		t.Fatal(err)
	}
}

func TestCheckoutRecoveryAfterCommitRetainsLateEdits(t *testing.T) {
	parent := t.TempDir()
	e := makeInstallEntry(t, parent, "notes", "old", "new", true)
	p, e, journal := prepareCheckoutTest(t, e)
	if err := p.applyCheckout(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	writeTestTransaction(t, journal, installStateCommitted, e)
	writeTreeValue(t, e.Rollback, "edit via open handle")
	if err := (installer{planID: "plan_test"}).recoverInstallTransaction(journal); err != nil {
		t.Fatal(err)
	}
	assertTreeValue(t, previousFiles(t, parent), "edit via open handle")
	assertTreeValue(t, e.Destination, "new")
	assertPathMissing(t, journal)
}

func TestCheckoutRefusesUnsafeChanges(t *testing.T) {
	for _, path := range []string{".", "..", filepath.Join("..", "outside"), "sub", filepath.Join("sub", "nested")} {
		d := checkoutDelta{PreviousFingerprint: "hash", Changes: []checkoutChange{{Path: "sub", Before: true}, {Path: path, After: true}}}
		if err := d.validate(); err == nil {
			t.Fatalf("accepted %q", path)
		}
	}
}
