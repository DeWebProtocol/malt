package workspace

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	// Bound per-plan watches; resource exhaustion always falls back to scans.
	maxWatchDirs      = 4096
	reconcileInterval = 5 * time.Minute
	dirty             = 1
	rebuild           = 2
)

// Watch coalesces filesystem notifications between scheduler ticks. Each
// plan owns a watch for one schedule revision. Events are only hints. Even a
// quiet watch periodically requires a full scan, and no event grants permission
// to publish or replace a file.
type Watch struct {
	planID    string
	roots     []string
	source    *fsnotify.Watcher
	done      chan struct{}
	pending   atomic.Uint32
	lastEvent atomic.Int64
	pruned    map[string]struct{}
	lastScan  time.Time
}

func NewWatch(planID string, roots []string) *Watch {
	w := &Watch{planID: planID, roots: roots}
	w.pending.Store(rebuild)
	return w
}

func (w *Watch) Changed() bool { return w != nil && w.pending.Load() != 0 }

func (w *Watch) Close() {
	if w != nil && w.source != nil {
		_ = w.source.Close()
		<-w.done
		w.source = nil
		w.pending.Store(0)
	}
}

// Subscribe to each directory before listing its contents. If any subtree
// cannot be covered, discard the partial watch and keep polling normally.
func (w *Watch) subscribe(ctx context.Context) error {
	source, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	w.source = source
	w.done = make(chan struct{})
	go w.collect(source)
	count := 0
	for _, root := range w.roots {
		err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err = ctx.Err(); err != nil {
				return err
			}
			if !d.IsDir() {
				if path == root {
					return fmt.Errorf("workspace root is not a directory")
				}
				return nil
			}
			if path != root {
				if _, excluded := w.pruned[path]; excluded {
					return fs.SkipDir
				}
			}
			count++
			if count > maxWatchDirs {
				return fmt.Errorf("workspace watch limit reached")
			}
			return source.Add(path)
		})
		if err != nil {
			return err
		}
	}
	if count == 0 {
		return fmt.Errorf("no watchable working directories")
	}
	return nil
}

func (w *Watch) collect(source *fsnotify.Watcher) {
	defer close(w.done)
	defer w.pending.Or(rebuild)
	for {
		select {
		case event, ok := <-source.Events:
			if !ok {
				return
			}
			w.lastEvent.Store(time.Now().UnixNano())
			// Renames and removals may invalidate a watch. A newly created
			// directory could already contain children. Resubscribe before
			// the next complete scan instead of trusting partial coverage.
			if event.Op&(fsnotify.Create|fsnotify.Rename|fsnotify.Remove) != 0 {
				w.pending.Or(rebuild)
			} else {
				w.pending.Or(dirty)
			}
		case _, ok := <-source.Errors:
			if !ok {
				return
			}
			w.pending.Or(rebuild)
		}
	}
}

type pollKey struct{}
type poll struct {
	watch   *Watch
	idle    bool
	scanned atomic.Bool
	pruned  atomic.Pointer[map[string]struct{}]
}

// Begin runs on the scheduler goroutine. Consume notifications before the
// scan, so edits during a scan remain pending for the next tick.
func (w *Watch) Begin(ctx context.Context, now time.Time) (context.Context, func(bool)) {
	if w == nil {
		return ctx, func(bool) {}
	}
	changes := w.pending.Swap(0)
	if w.source == nil || changes&rebuild != 0 {
		w.Close()
		w.lastScan = time.Time{}
		if err := w.subscribe(ctx); err != nil {
			w.Close()
		}
	}
	p := &poll{watch: w, idle: w.source != nil && changes == 0 && !w.lastScan.IsZero() && now.Before(w.lastScan.Add(reconcileInterval))}
	return context.WithValue(ctx, pollKey{}, p), func(success bool) {
		if !success || changes != 0 && !p.scanned.Load() {
			w.lastScan = time.Time{}
			return
		}
		if p.scanned.Load() {
			w.lastScan = now
			if dirs := p.pruned.Load(); dirs != nil && !maps.Equal(w.pruned, *dirs) {
				w.pruned = *dirs
				w.pending.Or(rebuild)
			}
		}
	}
}

// IdlePoll permits a read-only Head check. Any state change still needs
// the ordinary sync path with a fresh working-tree scan.
func IdlePoll(ctx context.Context, planID string) bool {
	p, _ := ctx.Value(pollKey{}).(*poll)
	return p != nil && p.watch.planID == planID && p.idle && !p.watch.Changed()
}

// Scanned records a real scan. Replaying a pending upload or fetching a
// remote Head alone cannot establish or renew this baseline.
func Scanned(ctx context.Context, planID string) {
	if p, _ := ctx.Value(pollKey{}).(*poll); p != nil && p.watch.planID == planID {
		p.scanned.Store(true)
	}
}

// SetPruned narrows subscriptions on the next rebuild. Only a successful
// scan can supply exclusions, never a pattern alone: ignored subtrees can
// still contain tracked files. Watching the parent catches renames and a
// periodic full scan recalibrates coverage when local rules change.
func SetPruned(ctx context.Context, planID string, dirs []string) {
	p, _ := ctx.Value(pollKey{}).(*poll)
	if p == nil || p.watch.planID != planID {
		return
	}
	set := make(map[string]struct{}, len(dirs))
	for _, name := range dirs {
		if filepath.IsAbs(name) {
			set[filepath.Clean(name)] = struct{}{}
		}
	}
	p.pruned.Store(&set)
}
