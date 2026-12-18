package backup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/dewebprotocol/malt-client/workspace"
)

// A projection is only needed for live working trees. Never apply local
// exclusions when verifying a remote snapshot or exporting an archive.
func (s *PlanService) liveProjection(ctx context.Context, dir string) (*projection, error) {
	if s.ignore == nil {
		return &projection{}, nil
	}
	for _, b := range s.plan.Bindings {
		if b.Source != dir {
			continue
		}
		tracked, err := s.trackedIndex()
		if err != nil {
			return nil, err
		}
		view, err := inspectBinding(ctx, dir, *s.ignore, s.ignorePath(), tracked[b.ID], &IgnorePreview{})
		if err != nil {
			return nil, err
		}
		return view, nil
	}
	return nil, fmt.Errorf("missing live workspace binding for %s", dir)
}

func projectedFingerprint(ctx context.Context, root *os.Root, name string, omitted map[string]bool) (string, error) {
	if omitted == nil {
		return fingerprintPinnedSource(ctx, root, name)
	}
	return visitSelection(ctx, root, name, func(p string) bool { return !omitted[p] }, nil)
}

func (s *PlanService) liveFingerprint(ctx context.Context, dir string) (string, error) {
	view, err := s.liveProjection(ctx, dir)
	if err != nil {
		return "", err
	}
	root, name, err := openPinnedSource(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return projectedFingerprint(ctx, root, name, view.omitted)
}

// A directory left only to hold ignored children is absent from the
// published snapshot, but can be reused by a later checkout. Keep counting
// its children as excluded and check each one for collisions.
func (entry *installTransactionEntry) projectCheckout(view *projection) {
	entry.fingerprintOmitted = view.omitted
	entry.omitted = view.omitted
	if len(view.containers) > 0 {
		entry.omitted = maps.Clone(view.omitted)
		// Containers were collected deepest first. Never reopen a child
		// inside a subtree that remains explicitly excluded.
		for i := len(view.containers) - 1; i >= 0; i-- {
			name := view.containers[i]
			if !entry.omitted[path.Dir(name)] {
				delete(entry.omitted, name)
			}
		}
	}
}

func (p *installRoot) checkFingerprint(ctx context.Context, entry *installTransactionEntry) (string, error) {
	root, err := p.root.OpenRoot(p.destination)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return projectedFingerprint(ctx, root, filepath.Base(entry.Destination), entry.fingerprintOmitted)
}

func (p *installRoot) liveNodes(ctx context.Context, entry *installTransactionEntry) (map[string]*treeNode, error) {
	root, err := p.root.OpenRoot(p.destination)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	nodes, err := scanManagedNodes(ctx, root, entry.omitted)
	if err != nil {
		return nil, err
	}
	for name := range entry.fingerprintOmitted {
		if !entry.omitted[name] {
			if node := nodes[filepath.FromSlash(name)]; node == nil || node.Kind != "dir" {
				return nil, fmt.Errorf("%w: local directory %q changed before checkout", ErrBackupConflict, name)
			}
		}
	}
	return nodes, nil
}

func (p *installRoot) liveDigest(ctx context.Context, entry *installTransactionEntry) (string, error) {
	nodes, err := p.liveNodes(ctx, entry)
	if err != nil {
		return "", err
	}
	return plaintextNodeFingerprint(nodes), nil
}

// Keep containers for ignored descendants even when the remote directory
// disappears. A colliding file, symlink or directory requires intervention.
func protectLocalPaths(before, after map[string]*treeNode, omitted map[string]bool) error {
	if len(omitted) == 0 {
		return nil
	}
	key := func(s string) string {
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			return strings.ToLower(s)
		}
		return s
	}
	names := make(map[string]string, len(after))
	for name := range after {
		names[key(name)] = name
	}
	for rel := range omitted {
		name := filepath.FromSlash(rel)
		// Only inspect the top of a pruned subtree.
		if _, exists := names[key(name)]; exists {
			return fmt.Errorf("%w: incoming path %q collides with ignored local data", ErrBackupConflict, rel)
		}
		for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
			if mapped, exists := names[key(parent)]; exists {
				if mapped != parent || after[mapped].Kind != "dir" {
					return fmt.Errorf("%w: cannot replace %q while it contains ignored local data", ErrBackupConflict, parent)
				}
				continue
			}
			if n := before[parent]; n != nil && n.Kind == "dir" {
				after[parent] = n
				names[key(parent)] = parent
			}
		}
	}
	return nil
}

func (p *installRoot) checkBusy(ctx context.Context, entry installTransactionEntry) error {
	if len(entry.Checkout.Changes) == 0 {
		return nil
	}
	paths := make([]string, 0, len(entry.Checkout.Changes))
	for _, c := range entry.Checkout.Changes {
		paths = append(paths, c.Path)
	}
	root, err := p.root.OpenRoot(p.destination)
	if err != nil {
		return err
	}
	return errors.Join(workspace.CheckOfficeCheckoutRoot(ctx, root, paths), root.Close())
}
