package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestStabilitySettings(t *testing.T) {
	for _, bad := range []WatchConfig{
		{Debounce: "soon"}, {Debounce: "-1s"}, {DeleteDelay: "-1s"},
		{StabilityInterval: "-1s"}, {StabilityChecks: -1}, {StabilityChecks: 1, StabilityInterval: "0s"},
	} {
		if err := bad.Validate(); err == nil {
			t.Fatalf("invalid configuration accepted: %+v", bad)
		}
	}
	for _, good := range []WatchConfig{{}, DefaultWatchConfig(), {Debounce: "5ms"}} {
		if err := good.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func stabilityFile(t *testing.T, dir, name, content string) Entry {
	t.Helper()
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(file)
	if err != nil {
		t.Fatal(err)
	}
	e, err := File(fi, strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestStabilityWindows(t *testing.T) {
	dir := t.TempDir()
	docs := Index{"docs": {"one": stabilityFile(t, dir, "one", "a"), "two": stabilityFile(t, dir, "two", "b")}}
	roots := map[string]string{"docs": dir}
	synctest.Test(t, func(t *testing.T) {
		cfg := DefaultWatchConfig()
		check := func(cfg WatchConfig, old, next Index, want time.Duration) {
			t.Helper()
			start := time.Now()
			if err := WaitStable(t.Context(), cfg, roots, old, next); err != nil {
				t.Fatal(err)
			}
			if got := time.Since(start); got != want {
				t.Fatalf("elapsed %s, want %s", got, want)
			}
		}
		check(WatchConfig{}, nil, docs, 0)
		check(cfg, docs, docs, 0)
		check(cfg, nil, docs, 2*time.Second)
		check(WatchConfig{Debounce: "4s"}, nil, docs, 4*time.Second)
		check(cfg, Index{"docs": {"removed": {}}}, docs, 5*time.Second)
		check(cfg, Index{"docs": {"removed": {}}}, nil, 5*time.Second)
		watch := NewWatch("p", nil)
		watch.lastEvent.Store(time.Now().Add(-time.Second).UnixNano())
		ctx := context.WithValue(t.Context(), pollKey{}, &poll{watch: watch})
		start := time.Now()
		if err := WaitStable(ctx, WatchConfig{Debounce: "2s"}, roots, nil, docs); err != nil {
			t.Fatal(err)
		}
		if got := time.Since(start); got != time.Second {
			t.Fatalf("missed debounce credit: %s", got)
		}
	})
}

func TestStabilityChangedDuringWait(t *testing.T) {
	for _, change := range []string{"change", "replace", "delete", "reappear", "cancel"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "sheet.xlsx")
			entry := stabilityFile(t, dir, "sheet.xlsx", "x")
			var old Index
			next := Index{"docs": {"sheet.xlsx": entry}}
			if change == "reappear" {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				old, next = next, nil
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				time.AfterFunc(500*time.Millisecond, func() {
					var err error
					switch change {
					case "change", "reappear":
						err = os.WriteFile(file, []byte("longer"), 0600)
					case "replace":
						err = os.Rename(file, file+".old")
						if err == nil {
							err = os.WriteFile(file, []byte("x"), 0600)
						}
						if err == nil {
							stamp := time.Unix(0, entry.Modified)
							err = os.Chtimes(file, stamp, stamp)
						}
					case "delete":
						err = os.Remove(file)
					case "cancel":
						cancel()
					}
					if err != nil {
						t.Errorf("mutate file: %v", err)
					}
				})
				want := ErrUnstable
				if change == "cancel" {
					want = context.Canceled
				}
				if err := WaitStable(ctx, DefaultWatchConfig(), map[string]string{"docs": dir}, old, next); !errors.Is(err, want) {
					t.Fatalf("expected %v, got %v", want, err)
				}
			})
		})
	}
}

func TestOfficeOwnerDefersOnlyAffectedPaths(t *testing.T) {
	for _, tc := range []struct{ document, owner string }{
		{"Document.docx", "~$cument.docx"},
		{"Report.DOCX", "~$report.docx"},
		{"Report.xlsx", "~$eport.XLSX"},
		{"项目总结.pptx", "~$总结.pptx"},
		{"sheet.ods", ".~lock.sheet.ods#"},
	} {
		t.Run(tc.document, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "nested")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			entry := stabilityFile(t, dir, tc.document, "edited")
			stabilityFile(t, dir, tc.owner, "owner")
			for _, path := range []string{"nested/" + tc.document, "nested", filepath.Join("nested", tc.owner)} {
				if err := CheckOfficeCheckout(root, []string{path}); !errors.Is(err, ErrOfficeBusy) {
					t.Fatalf("%q not protected: %v", path, err)
				}
			}
			if err := CheckOfficeCheckout(root, []string{"nested/another.docx", tc.document}); err != nil {
				t.Fatal(err)
			}
			if err := WaitStable(t.Context(), WatchConfig{Debounce: "1ms"}, map[string]string{"docs": dir}, nil, Index{"docs": {tc.document: entry}}); err != nil {
				t.Fatalf("owner interfered with staging: %v", err)
			}
			if err := os.Remove(filepath.Join(dir, tc.owner)); err != nil {
				t.Fatal(err)
			}
			if err := CheckOfficeCheckout(root, []string{"nested/" + tc.document, "nested"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStabilityPrunedWatchRebuild(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "build")
	if err := os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	w := NewWatch("p", []string{dir})
	defer w.Close()
	ctx, finish := w.Begin(t.Context(), time.Now())
	if w.source == nil {
		t.Skip("no filesystem notifications on this volume")
	}
	SetPruned(ctx, "p", []string{cache})
	Scanned(ctx, "p")
	finish(false)
	if len(w.pruned) != 0 {
		t.Fatal("failed scan altered subscriptions")
	}
	ctx, finish = w.Begin(t.Context(), time.Now())
	SetPruned(ctx, "p", []string{cache})
	Scanned(ctx, "p")
	finish(true)
	if !w.Changed() {
		t.Fatal("new exclusion did not trigger rebuild")
	}
	ctx, finish = w.Begin(t.Context(), time.Now())
	if w.source == nil || slices.Contains(w.source.WatchList(), cache) {
		t.Fatal("watch includes pruned directory")
	}
	SetPruned(ctx, "p", nil)
	Scanned(ctx, "p")
	finish(true)
	_, finish = w.Begin(t.Context(), time.Now())
	if w.source == nil || !slices.Contains(w.source.WatchList(), cache) {
		t.Fatal("missing restored subscription")
	}
	finish(true)
}

func TestStabilityCaseOnlyRename(t *testing.T) {
	dir := t.TempDir()
	original := stabilityFile(t, dir, "note", "unchanged")
	if err := os.Rename(filepath.Join(dir, "note"), filepath.Join(dir, "Note")); err != nil {
		t.Fatal(err)
	}
	err := WaitStable(t.Context(), WatchConfig{DeleteDelay: "1ms"}, map[string]string{"docs": dir}, Index{"docs": {"note": original}}, Index{"docs": {"Note": original}})
	if err != nil {
		t.Fatal(err)
	}
}
