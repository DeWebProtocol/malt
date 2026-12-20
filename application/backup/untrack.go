package backup

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"strings"

	"github.com/dewebprotocol/malt-client/workspace"
)

type untrackPath struct {
	binding   Binding
	name      string
	directory bool
}

// IgnoreUntrack stages exactly one explicit removal from the managed tree.
// It never unlinks the user's file, installs a tree or directly calls Push.
func (s *PlanService) IgnoreUntrack(ctx context.Context, binding, name string) (*Result, error) {
	if err := s.allowPublish(); err != nil {
		return nil, err
	}
	unlock, err := s.lockWorkspace()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if s.ignore == nil {
		return nil, fmt.Errorf("no ignore settings")
	}
	if binding == "" && len(s.plan.Bindings) != 1 {
		return nil, fmt.Errorf("specify a binding ID")
	}
	name = strings.TrimSuffix(filepath.ToSlash(name), "/")
	if name == "." || !fs.ValidPath(name) || !filepath.IsLocal(name) {
		return nil, fmt.Errorf("expected a binding-relative path")
	}
	for _, b := range s.plan.Bindings {
		if binding != "" && binding != b.ID {
			continue
		}
		target := &untrackPath{binding: b, name: name}
		return s.prepareLocked(ctx, "Stop tracking "+name, localCommit, target)
	}
	return nil, fmt.Errorf("unknown binding ID %q", binding)
}

func (t *untrackPath) excluding(index workspace.Index) (workspace.Index, error) {
	tree := index[t.binding.ID]
	entry, ok := tree[t.name]
	if !ok {
		return nil, fmt.Errorf("%q is not a tracked path", t.name)
	}
	t.directory = entry.Mode.IsDir()
	copyIndex := maps.Clone(index)
	trimmed := maps.Clone(tree)
	for name := range trimmed {
		if name == t.name || strings.HasPrefix(name, t.name+"/") {
			delete(trimmed, name)
		}
	}
	copyIndex[t.binding.ID] = trimmed
	return copyIndex, nil
}

func (s *PlanService) checkUntrack(t untrackPath, p planProjection) error {
	b := t.binding
	root, _, err := openPinnedSource(b.Source)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(filepath.FromSlash(t.name))
	if err != nil {
		return err
	}
	m, err := workspace.LoadIgnore(root, *s.ignore, s.ignorePath())
	if err != nil {
		return err
	}
	match, err := m.Match(t.name, info.IsDir())
	if err != nil {
		return err
	}
	if info.IsDir() != t.directory || !match.Ignored || !p.views[b.ID].omitted[t.name] {
		return fmt.Errorf("an approved rule must exclude the entire path %q before untracking it", t.name)
	}
	return nil
}
