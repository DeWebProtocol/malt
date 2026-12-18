package workspace

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWatchCalibratesOnlyAfterSuccessfulScan(t *testing.T) {
	w := NewWatch("docs", []string{t.TempDir()})
	defer w.Close()
	now := time.Now()
	run := func(at time.Time, idle, scan, success bool) {
		t.Helper()
		ctx, finish := w.Begin(t.Context(), at)
		if IdlePoll(ctx, "docs") != idle || IdlePoll(ctx, "other") {
			t.Fatalf("unexpected poll hint, expected idle=%t", idle)
		}
		if scan {
			Scanned(ctx, "docs")
		}
		finish(success)
	}
	run(now, false, false, true) // replaying a pending commit
	if w.source == nil {
		t.Skip("no filesystem notifications on this volume")
	}
	run(now, false, true, true)
	run(now.Add(time.Second), true, false, true)
	run(now.Add(reconcileInterval), false, true, false)
	run(now.Add(reconcileInterval), false, true, true)
	ctx, finish := w.Begin(t.Context(), now.Add(reconcileInterval))
	if !IdlePoll(ctx, "docs") {
		t.Fatal("expected idle after calibration")
	}
	w.pending.Or(dirty)
	if IdlePoll(ctx, "docs") {
		t.Fatal("new event lost during Head check")
	}
	finish(true)
	run(now.Add(reconcileInterval), false, false, true)
	run(now.Add(reconcileInterval), false, true, true)
	run(now.Add(reconcileInterval), true, false, true)
	w.pending.Or(rebuild)
	run(now.Add(reconcileInterval), false, true, true)
}

func TestWatchCoalescesEditsAndResubscribes(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "child")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	w := NewWatch("docs", []string{root})
	defer w.Close()
	expectEvent := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !w.Changed() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !w.Changed() {
			t.Fatal("missed filesystem change")
		}
	}
	ctx, finish := w.Begin(t.Context(), time.Now())
	if w.source == nil {
		t.Skip("no filesystem notifications on this volume")
	}
	Scanned(ctx, "docs")
	// A change during a poll cannot be cleared by successfully ending that poll.
	sub := filepath.Join(nested, "new")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for w.pending.Load()&rebuild == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if w.pending.Load()&rebuild == 0 {
		t.Fatal("new directory did not invalidate watch coverage")
	}
	finish(true)
	if !w.Changed() {
		t.Fatal("change during scan forgotten")
	}
	ctx, finish = w.Begin(t.Context(), time.Now())
	if IdlePoll(ctx, "docs") || w.source == nil {
		t.Fatal("lost topology change")
	}
	Scanned(ctx, "docs")
	finish(true)
	file := filepath.Join(sub, "new.txt")
	for _, body := range []string{"one", "two"} {
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	expectEvent()
	w.Close()
	if w.Changed() {
		t.Fatal("stale watcher still active")
	}
}

func TestWatchMissingDirectoryFallsBackToScanning(t *testing.T) {
	w := NewWatch("docs", []string{t.TempDir(), filepath.Join(t.TempDir(), "missing")})
	defer w.Close()
	for i := 0; i < 2; i++ {
		ctx, finish := w.Begin(t.Context(), time.Now())
		if IdlePoll(ctx, "docs") || w.source != nil {
			t.Fatal("partial registration accepted")
		}
		Scanned(ctx, "docs")
		finish(true)
		if w.Changed() {
			t.Fatal("failed subscription caused hot retry")
		}
	}
}
