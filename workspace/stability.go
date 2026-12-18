package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// WatchConfig sets local timing only. No observation can grant permission
// to overwrite a file or publish changes to a different parent.
type WatchConfig struct {
	Debounce          string `json:"debounce"`
	StabilityInterval string `json:"stability_interval"`
	StabilityChecks   int    `json:"stability_checks"`
	DeleteDelay       string `json:"delete_delay"`
}

func DefaultWatchConfig() WatchConfig {
	return WatchConfig{Debounce: "2s", StabilityInterval: "1s", StabilityChecks: 2, DeleteDelay: "5s"}
}

type watchTiming struct {
	debounce, interval, deletion time.Duration
}

func (c WatchConfig) timing() (watchTiming, error) {
	var d watchTiming
	for _, v := range []struct {
		field, value string
		parsed       *time.Duration
	}{
		{"debounce", c.Debounce, &d.debounce},
		{"stability_interval", c.StabilityInterval, &d.interval},
		{"delete_delay", c.DeleteDelay, &d.deletion},
	} {
		if v.value == "" {
			continue
		}
		duration, err := time.ParseDuration(v.value)
		if err != nil || duration < 0 {
			return d, fmt.Errorf("workspace.watch.%s must be a nonnegative duration", v.field)
		}
		*v.parsed = duration
	}
	if c.StabilityChecks < 0 || c.StabilityChecks > 0 && d.interval <= 0 {
		return d, fmt.Errorf("workspace.watch requires nonnegative stability_checks and a positive stability_interval when enabled")
	}
	return d, nil
}

func (c WatchConfig) Validate() error {
	_, err := c.timing()
	return err
}

// ErrUnstable indicates that the index no longer describes the working tree.
// Retry from a fresh scan. In particular, a disappearing document may be an
// editor exchanging its old and new versions rather than a real deletion.
var ErrUnstable = errors.New("working tree changed during the stability check, rescan before publishing")

type observedPath struct {
	root    *os.Root
	name    string
	entry   Entry
	deleted bool
	initial os.FileInfo
	next    Tree
}

func (p *observedPath) verify() error {
	info, err := p.root.Lstat(p.name)
	if p.deleted && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnstable, err)
	}
	if p.deleted {
		// A case-only rename can still be found under the old spelling
		// on a case-insensitive filesystem. Require both a new indexed
		// name and the absence of the old directory entry.
		parent, base := filepath.Dir(p.name), filepath.Base(p.name)
		entries, readErr := fs.ReadDir(p.root.FS(), filepath.ToSlash(parent))
		if readErr != nil {
			return readErr
		}
		renamed := false
		for _, entry := range entries {
			if entry.Name() == base {
				return fmt.Errorf("%w: %s reappeared", ErrUnstable, p.name)
			}
			if strings.EqualFold(entry.Name(), base) {
				if _, ok := p.next[filepath.ToSlash(filepath.Join(parent, entry.Name()))]; ok {
					renamed = true
				}
			}
		}
		if renamed {
			return nil
		}
		return fmt.Errorf("%w: %s reappeared", ErrUnstable, p.name)
	}
	if info.Mode() != p.entry.Mode ||
		info.Mode().IsRegular() && (info.Size() != p.entry.Size || info.ModTime().UnixNano() != p.entry.Modified) {
		return fmt.Errorf("%w: %s", ErrUnstable, p.name)
	}
	// On Windows file IDs may be resolved lazily. Resolve the first one
	// before waiting so a replacement with identical timestamps is detected.
	if p.initial == nil {
		p.initial = info
	}
	if !os.SameFile(p.initial, info) {
		return fmt.Errorf("%w: %s was replaced", ErrUnstable, p.name)
	}
	return nil
}

// WaitStable samples all changed, filtered paths over one shared time window.
// The caller still needs to verify its pinned source fingerprint when staging.
// The zero configuration does not delay programmatic snapshots.
func WaitStable(ctx context.Context, cfg WatchConfig, roots map[string]string, old, next Index) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	timing, err := cfg.timing()
	if err != nil {
		return err
	}
	if cfg.StabilityChecks == 0 && timing.debounce == 0 && timing.deletion == 0 {
		return nil
	}

	opened := make(map[string]*os.Root)
	defer func() {
		for _, root := range opened {
			resultErr = errors.Join(resultErr, root.Close())
		}
	}()
	var paths []observedPath
	var deleted, updated bool
	for _, change := range old.Diff(next, false) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if change.Path == "" {
			continue
		}
		path := filepath.FromSlash(change.Path)
		if !filepath.IsLocal(path) || filepath.Clean(path) != path || path == "." {
			return fmt.Errorf("invalid workspace path %q", change.Path)
		}
		entry, exists := next[change.Binding][change.Path]
		if !exists {
			// Only probe the outermost deletion. A deleted directory may
			// have become a file or a symlink, making its children invalid.
			dir := filepath.Dir(path)
			if dir != "." && !next[change.Binding][filepath.ToSlash(dir)].Mode.IsDir() {
				continue
			}
			deleted = true
		} else {
			updated = true
		}
		root := opened[change.Binding]
		if root == nil {
			source, ok := roots[change.Binding]
			if !ok || source == "" {
				return fmt.Errorf("missing workspace binding %q", change.Binding)
			}
			root, err = os.OpenRoot(source)
			if err != nil {
				return err
			}
			opened[change.Binding] = root
		}
		p := observedPath{root: root, name: path, entry: entry, deleted: !exists, next: next[change.Binding]}
		if err := p.verify(); err != nil {
			return err
		}
		paths = append(paths, p)
	}
	if len(paths) == 0 {
		return nil
	}
	// Count time already spent coalescing notifications. Deletion grace
	// starts when the absence is first verified, including on a manual sync.
	delay := timing.debounce
	if p, _ := ctx.Value(pollKey{}).(*poll); p != nil {
		if last := p.watch.lastEvent.Load(); last != 0 {
			delay -= max(0, time.Since(time.Unix(0, last)))
		}
	}
	if deleted {
		delay = max(delay, timing.deletion)
	}
	until := time.Now().Add(delay)
	checks := cfg.StabilityChecks
	if !updated {
		checks = 0
	}
	for checks > 0 || time.Until(until) > 0 {
		wait := time.Until(until)
		if checks > 0 {
			wait = timing.interval
			checks--
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		for i := range paths {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := paths[i].verify(); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}
