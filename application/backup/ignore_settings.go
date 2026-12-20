package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/dewebprotocol/malt-client/internal/durablefile"
	"github.com/dewebprotocol/malt-client/internal/securefile"
	"github.com/dewebprotocol/malt-client/workspace"
)

type IgnoreExplanation struct {
	Binding  string                `json:"binding"`
	Path     string                `json:"path"`
	Tracked  bool                  `json:"tracked"`
	Ignored  bool                  `json:"ignored"`
	Match    workspace.IgnoreMatch `json:"match"`
	Warnings []string              `json:"warnings,omitempty"`
}

func (s *PlanService) IgnoreCheck(ctx context.Context, binding, name string) (IgnoreExplanation, error) {
	var out IgnoreExplanation
	unlock, err := s.lockWorkspace()
	if err != nil {
		return out, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if s.ignore == nil {
		return out, fmt.Errorf("no workspace ignore settings")
	}
	if len(s.plan.Bindings) > 1 && binding == "" {
		return out, fmt.Errorf("specify a binding ID")
	}
	for _, b := range s.plan.Bindings {
		if binding != "" && b.ID != binding && b.Name != binding {
			continue
		}
		name = filepath.ToSlash(name)
		dir := strings.HasSuffix(name, "/")
		name = strings.TrimSuffix(name, "/")
		if !fs.ValidPath(name) || name == "." || !filepath.IsLocal(name) {
			return out, fmt.Errorf("expected a binding-relative path")
		}
		root, _, err := openPinnedSource(b.Source)
		if err != nil {
			return out, err
		}
		defer root.Close()
		m, err := workspace.LoadIgnore(root, *s.ignore, s.ignorePath())
		if err != nil {
			return out, err
		}
		if info, e := root.Lstat(filepath.FromSlash(name)); e == nil {
			dir = info.IsDir()
		} else if !errors.Is(e, os.ErrNotExist) {
			return out, e
		}
		out.Match, err = m.Match(name, dir)
		if err != nil {
			return out, err
		}
		tree, err := s.trackedIndex()
		if err != nil {
			return out, err
		}
		out.Binding, out.Path = b.ID, name
		_, out.Tracked = tree[b.ID][name]
		out.Ignored = out.Match.Ignored && !out.Tracked
		out.Warnings = m.Warnings()
		return out, nil
	}
	return out, fmt.Errorf("unknown binding %q", binding)
}

func (s *PlanService) trackedIndex() (workspace.Index, error) {
	last, err := s.lastBackup()
	if err != nil {
		return nil, err
	}
	pending, err := s.history.Pending()
	if err != nil {
		return nil, err
	}
	if pending != nil {
		last = &pending.Result
	} else if err := s.resumeInstalledCheckout(last); err != nil {
		return nil, err
	}
	return workspace.Load(s.indexDir(), last.IndexID)
}

type IgnoreSettings struct {
	Config    workspace.IgnoreConfig `json:"config"`
	LocalFile string                 `json:"local_file"`
	Local     string                 `json:"local"`
	Global    string                 `json:"global"`
	Priority  []string               `json:"priority"`
}

func readSettingsFile(name, fallback string) (string, error) {
	if name == "" {
		return fallback, nil
	}
	info, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return fallback, nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 8<<20 {
		return "", fmt.Errorf("invalid ignore settings file %s", name)
	}
	data, err := os.ReadFile(name)
	return string(data), err
}

func (s *PlanService) IgnoreList(ctx context.Context) (IgnoreSettings, error) {
	var out IgnoreSettings
	unlock, err := s.lockWorkspace()
	if err != nil {
		return out, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if s.ignore == nil {
		return out, fmt.Errorf("no workspace ignore settings")
	}
	out.Config = *s.ignore
	out.LocalFile = s.ignorePath()
	out.Priority = []string{"workspace", ".maltignore", ".stignore", ".gitignore", "global"}
	out.Local, err = readSettingsFile(s.ignorePath(), "")
	if err != nil {
		return out, err
	}
	if name := s.ignore.GlobalFile; name != "" {
		home, e := os.UserHomeDir()
		if e != nil {
			return out, e
		}
		if filepath.Clean(name) != filepath.Join(home, ".malt-client", "ignore") {
			if _, err := os.Lstat(name); err != nil {
				return out, err
			}
		}
	}
	out.Global, err = readSettingsFile(s.ignore.GlobalFile, workspace.DefaultIgnoreRules)
	return out, err
}

func (s *PlanService) IgnoreAdd(ctx context.Context, pattern string) error {
	if strings.TrimSpace(pattern) == "" || strings.ContainsAny(pattern, "\n\r\x00") || strings.HasPrefix(pattern, "#") {
		return fmt.Errorf("enter one ignore pattern")
	}
	unlock, err := s.lockWorkspace()
	if err != nil {
		return err
	}
	defer unlock()
	if s.ignore == nil {
		return fmt.Errorf("no workspace ignore settings")
	}
	file := s.ignorePath()
	prev, err := readSettingsFile(file, "")
	if err != nil {
		return err
	}
	if prev != "" && !strings.HasSuffix(prev, "\n") {
		prev += "\n"
	}
	f, err := os.CreateTemp(filepath.Dir(file), ".ignore-*")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer os.Remove(temp)
	if err = securefile.Secure(temp); err == nil {
		_, err = f.WriteString(prev + pattern + "\n")
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	for _, binding := range s.plan.Bindings {
		if err := ctx.Err(); err != nil {
			return err
		}
		root, _, err := openPinnedSource(binding.Source)
		if err != nil {
			return err
		}
		_, err = workspace.LoadIgnore(root, *s.ignore, temp)
		if err = errors.Join(err, root.Close()); err != nil {
			return err
		}
	}
	if err := os.Rename(temp, file); err != nil {
		return err
	}
	return durablefile.SyncParent(file)
}
