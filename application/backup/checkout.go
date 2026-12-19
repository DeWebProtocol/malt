package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// A checkout journals disjoint paths, never the entire directory index.
// Replacing a subtree and editing one of its descendants in the same
// transaction would make recovery ambiguous, so a subtree gets one entry.
type checkoutDelta struct {
	Changes             []checkoutChange `json:"changes"`
	PreviousFingerprint string           `json:"previous_fingerprint"`
}

type checkoutChange struct {
	Path   string `json:"path"`
	Before bool   `json:"before"`
	After  bool   `json:"after"`
}

func (d *checkoutDelta) validate() error {
	if d.PreviousFingerprint == "" {
		return fmt.Errorf("missing checkout fingerprint")
	}
	seen := make(map[string]bool, len(d.Changes))
	for _, c := range d.Changes {
		if !c.Before && !c.After || !filepath.IsLocal(c.Path) || c.Path == "." ||
			!utf8.ValidString(c.Path) || strings.ContainsRune(c.Path, 0) || filepath.Clean(c.Path) != c.Path || seen[c.Path] {
			return fmt.Errorf("invalid checkout path %q", c.Path)
		}
		seen[c.Path] = true
	}
	for path := range seen {
		for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
			if seen[dir] {
				return fmt.Errorf("overlapping checkout paths %q and %q", dir, path)
			}
		}
	}
	return nil
}

func (p *installRoot) nodes(ctx context.Context, name string) (map[string]*treeNode, error) {
	root, err := p.root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return scanPlaintextRoot(ctx, root)
}

func (p *installRoot) planCheckout(ctx context.Context, entry *installTransactionEntry) error {
	after, err := p.nodes(ctx, p.next)
	if err != nil {
		return err
	}
	if !entry.HadCurrent {
		entry.InstalledFingerprint = plaintextNodeFingerprint(after)
		return nil
	}
	before, err := p.liveNodes(ctx, entry)
	if err != nil {
		return err
	}
	entry.OriginalFingerprint = plaintextNodeFingerprint(before)
	// Explicit restores can replace the destination as a unit. Sync and
	// conflict resolution must leave unchanged working files in place.
	if strings.HasPrefix(p.staging, ".malt-sync-") {
		if err := preserveLocalEdits(before, after, entry.keepLocal); err != nil {
			return err
		}
		if err := protectLocalPaths(before, after, entry.omitted); err != nil {
			return err
		}
		entry.Checkout = diffCheckout(before, after, entry.Plain)
		if len(entry.Checkout.Changes) > 0 {
			// Both installation and rollback need exclusive links. Detect
			// unsupported filesystems before displacing any user files.
			probe := filepath.Join(p.staging, "link-check")
			if err := p.root.Link(entry.ParentPin, probe); err != nil {
				return fmt.Errorf("safe checkout requires hard-link support: %w", err)
			}
			if err := p.root.Remove(probe); err != nil {
				return err
			}
		}
	}
	entry.InstalledFingerprint = plaintextNodeFingerprint(after)
	return nil
}

func diffCheckout(before, after map[string]*treeNode, plain bool) *checkoutDelta {
	paths := make([]string, 0, len(before)+len(after))
	for path := range before {
		paths = append(paths, path)
	}
	for path := range after {
		if before[path] == nil {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths) // A directory precedes all its children.
	covered := make(map[string]bool)
	previous := make(map[string]*treeNode)
	d := &checkoutDelta{}
	for _, path := range paths {
		if !covered[filepath.Dir(path)] {
			old, next := before[path], after[path]
			if old != nil && next != nil {
				if plain && old.Kind == next.Kind && old.Digest == next.Digest && old.Link == next.Link {
					// UnixFS does not transport host permissions. The live
					// mode of an unchanged file survives checkout.
					next.Mode = old.Mode
					continue
				}
				if sameTreeNode(old, next) && (old.Kind != "file" || old.Modified == next.Modified) {
					continue
				}
			}
			d.Changes = append(d.Changes, checkoutChange{
				Path: path, Before: before[path] != nil, After: after[path] != nil,
			})
		}
		covered[path] = true
		if before[path] != nil {
			previous[path] = before[path]
		}
	}
	d.PreviousFingerprint = plaintextNodeFingerprint(previous)
	return d
}

// Prepare all undo paths before exposing any replacement. Rehash the
// displaced objects themselves: an editor can save a previously scanned
// file while the scanner is still checking another subtree.
func (p *installRoot) applyCheckout(ctx context.Context, entry installTransactionEntry) error {
	d := entry.Checkout
	if err := p.checkBusy(ctx, entry); err != nil {
		return err
	}
	for _, c := range d.Changes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.Before {
			if err := p.preserve(c.Path, p.rollback); err != nil {
				return err
			}
		}
	}
	if err := p.verifyPrevious(ctx, d); err != nil {
		return err
	}
	for _, c := range d.Changes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.After {
			if err := p.place(c.Path, p.next); err != nil {
				return err
			}
		}
	}
	installed, err := p.liveDigest(ctx, &entry)
	if err != nil {
		return err
	}
	if installed != entry.InstalledFingerprint {
		return fmt.Errorf("working tree changed during checkout")
	}
	return p.verifyPrevious(ctx, d)
}

func (p *installRoot) verifyPrevious(ctx context.Context, d *checkoutDelta) error {
	exists, err := pathExistsRoot(p.root, p.rollback)
	if err != nil {
		return err
	}
	var previous map[string]*treeNode
	if exists {
		previous, err = p.nodes(ctx, p.rollback)
		if err != nil {
			return err
		}
		// These are newly made containers, not displaced directories.
		for _, c := range d.Changes {
			for dir := filepath.Dir(c.Path); dir != "."; dir = filepath.Dir(dir) {
				delete(previous, dir)
			}
		}
	}
	if plaintextNodeFingerprint(previous) != d.PreviousFingerprint {
		return fmt.Errorf("a local edit was saved during checkout")
	}
	return nil
}

// Do not write through a directory that became a symlink after the scan.
// Root additionally constrains filesystem operations to the pinned parent.
func (p *installRoot) checkParents(path string) error {
	for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
		info, err := p.root.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("checkout parent changed: %s", dir)
		}
	}
	return nil
}

func (p *installRoot) syncDir(path string) error {
	dir, err := p.root.OpenRoot(path)
	if err != nil {
		return err
	}
	return errors.Join(syncRoot(dir), dir.Close())
}

func (p *installRoot) preserve(path, into string) error {
	live := filepath.Join(p.destination, path)
	target := filepath.Join(into, path)
	if err := p.checkParents(live); err != nil {
		return err
	}
	dir := filepath.Dir(target)
	if exists, err := pathExistsRoot(p.root, dir); err != nil {
		return err
	} else if !exists {
		if err := p.root.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		// Make the undo directory durably reachable before moving the
		// only copy of any live file into it.
		for ancestor := dir; ancestor != "."; ancestor = filepath.Dir(ancestor) {
			if err := p.syncDir(ancestor); err != nil {
				return err
			}
		}
		if err := syncRoot(p.root); err != nil {
			return err
		}
	}
	if err := p.checkParents(target); err != nil {
		return err
	}
	if exists, err := pathExistsRoot(p.root, target); err != nil || exists {
		return errors.Join(fmt.Errorf("cannot replace recovery path %s", target), err)
	}
	if err := p.root.Rename(live, target); err != nil {
		return err
	}
	return errors.Join(p.syncDir(dir), p.syncDir(filepath.Dir(live)))
}

// A regular rename can replace a new file that appeared after the last
// check. Publish non-directories with exclusive link semantics instead.
// A directory rename cannot replace a file or non-empty directory.
func (p *installRoot) place(path, from string) error {
	live := filepath.Join(p.destination, path)
	source := filepath.Join(from, path)
	if err := p.checkParents(live); err != nil {
		return err
	}
	if err := p.checkParents(source); err != nil {
		return err
	}
	info, err := p.root.Lstat(source)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if exists, err := pathExistsRoot(p.root, live); err != nil || exists {
			return errors.Join(fmt.Errorf("directory appeared during checkout: %s", path), err)
		}
		if err := p.root.Rename(source, live); err != nil {
			return err
		}
		return errors.Join(p.syncDir(filepath.Dir(live)), p.syncDir(filepath.Dir(source)))
	}
	if err := p.root.Link(source, live); err != nil {
		return fmt.Errorf("checkout could not create %s exclusively: %w", path, err)
	}
	return p.syncDir(filepath.Dir(live))
}

// The durable delta is written before any mutation. A missing previous
// path means it was never displaced or rollback has already restored it.
// Files are installed with a hard link, directories by moving the staged
// tree. An unrelated file racing with a create must be left untouched.
func (p *installRoot) rollbackCheckout(entry installTransactionEntry) (bool, error) {
	quarantined, err := pathExistsRoot(p.root, p.quarantine)
	if err != nil {
		return false, err
	}
	if exists, err := pathExistsRoot(p.root, p.staging); err != nil || !exists {
		return quarantined, err // cleanup completed before journal removal
	}
	for _, c := range entry.Checkout.Changes {
		previous, err := p.root.Lstat(filepath.Join(p.rollback, c.Path))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if c.Before && previous == nil {
			continue
		}
		live, err := p.root.Lstat(filepath.Join(p.destination, c.Path))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if live != nil {
			if c.Before && os.SameFile(previous, live) {
				continue // previous hard link was restored
			}
			if !c.Before {
				next, err := p.root.Lstat(filepath.Join(p.next, c.Path))
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return false, err
				}
				if next != nil && !os.SameFile(next, live) {
					continue
				}
				if exists, err := pathExistsRoot(p.root, filepath.Join(p.quarantine, c.Path)); err != nil {
					return false, err
				} else if exists {
					continue // user independently recreated it after rollback
				}
			}
			// This path was writable between publication and recovery. Move
			// the actual object out, preserving edits and open file handles.
			if err := p.preserve(c.Path, p.quarantine); err != nil {
				return false, err
			}
			quarantined = true
		}
		if c.Before {
			if err := p.place(c.Path, p.rollback); err != nil {
				return false, err
			}
		}
	}
	return quarantined, nil
}

// Even after a successful verification, a previously opened handle can
// write to the displaced file. Keep the originals outside the worktree in
// their private container, not in the disposable next snapshot.
func (p *installRoot) retainPrevious() error {
	exists, err := pathExistsRoot(p.root, p.rollback)
	if err != nil || !exists {
		return err
	}
	if err := p.root.RemoveAll(p.next); err != nil {
		return err
	}
	if err := p.syncDir(p.staging); err != nil {
		return err
	}
	id := strings.TrimPrefix(strings.TrimPrefix(p.staging, ".malt-sync-"), ".malt-restore-")
	name := ".malt-previous-" + id
	if err := p.root.Rename(p.staging, name); err != nil {
		return err
	}
	return syncRoot(p.root)
}
