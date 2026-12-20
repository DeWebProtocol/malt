package backup

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/dewebprotocol/malt-client/workspace"
)

// IgnorePreview counts pruned directories once without reading their contents.
type IgnorePreview struct {
	Digest        string   `json:"digest"`
	Included      int      `json:"included"`
	Ignored       int      `json:"ignored"`
	IncludedBytes int64    `json:"included_bytes"`
	IgnoredBytes  int64    `json:"ignored_bytes"`
	Warnings      []string `json:"warnings,omitempty"`
	Changes       []string `json:"changes,omitempty"`
	Examples      []string `json:"ignored_examples,omitempty"`
}

type projection struct {
	selected   map[string]bool
	omitted    map[string]bool
	containers []string
	pruned     []string
	rules      string
	project    bool
}

func (p *projection) filter() func(string) bool {
	if p == nil {
		return nil
	}
	return func(name string) bool { return p.selected[name] }
}

type planProjection struct {
	views    map[string]*projection
	rules    map[string]string
	preview  IgnorePreview
	previous workspace.Index
}

func (s *PlanService) ignorePath() string { return s.lockPath + ".ignore" }

func PreviewBinding(ctx context.Context, source string, cfg workspace.IgnoreConfig, localFile string) (IgnorePreview, error) {
	var out IgnorePreview
	view, err := inspectBinding(ctx, source, cfg, localFile, nil, &out)
	if err == nil {
		out.Digest = view.rules
	}
	return out, err
}

// Freeze the selection for every pass, including the encrypted builder.
// Unknown entries arriving during a scan belong to the next transaction.
func inspectBinding(ctx context.Context, source string, cfg workspace.IgnoreConfig, local string, tracked workspace.Tree, out *IgnorePreview) (*projection, error) {
	root, _, err := openPinnedSource(source)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	matcher, err := workspace.LoadIgnore(root, cfg, local)
	if err != nil {
		return nil, err
	}
	view := &projection{selected: map[string]bool{"": true}, omitted: map[string]bool{}}
	children := map[string]bool{}
	managed := map[string]bool{}
	var dirs []string
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		children[path.Dir(name)] = true
		decision, err := matcher.Match(name, entry.IsDir())
		if err != nil {
			return err
		}
		_, known := tracked[name]
		ignored := decision.Ignored && !known
		if entry.IsDir() {
			if ignored && matcher.CanPrune(name) {
				view.pruned = append(view.pruned, filepath.Join(source, filepath.FromSlash(name)))
				view.omitted[name] = true
				out.Ignored++
				if len(out.Examples) < 20 {
					out.Examples = append(out.Examples, name+"/")
				}
				return fs.SkipDir
			}
			dirs = append(dirs, name)
			if !ignored {
				view.selected[name] = true
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if ignored {
			view.omitted[name] = true
			out.Ignored++
			out.IgnoredBytes += info.Size()
			if len(out.Examples) < 20 {
				out.Examples = append(out.Examples, name)
			}
		} else {
			view.selected[name] = true
			managed[path.Dir(name)] = true
			out.Included++
			out.IncludedBytes += info.Size()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// A container left behind only for ignored files must not reappear as
	// a new managed directory on the next sync. Keep real empty directories.
	for i := len(dirs) - 1; i >= 0; i-- {
		name := dirs[i]
		_, known := tracked[name]
		if known || managed[name] || view.selected[name] && !children[name] {
			view.selected[name] = true
			managed[path.Dir(name)] = true
		} else {
			if view.selected[name] {
				view.containers = append(view.containers, name)
			}
			delete(view.selected, name)
			view.omitted[name] = true
		}
	}
	view.rules = matcher.Digest()
	view.project = matcher.HasProjectRules()
	out.Warnings = append(out.Warnings, matcher.Warnings()...)
	return view, nil
}

func (s *PlanService) inspect(ctx context.Context, previous workspace.Index) (planProjection, error) {
	p := planProjection{views: map[string]*projection{}, previous: previous}
	if s.ignore == nil {
		return p, nil
	}
	p.rules = map[string]string{}
	for _, b := range s.plan.Bindings {
		if err := ValidateSource(b.Source, s.protected); err != nil {
			return p, err
		}
		view, err := inspectBinding(ctx, b.Source, *s.ignore, s.ignorePath(), previous[b.ID], &p.preview)
		if err != nil {
			return p, fmt.Errorf("inspect ignore rules in %s: %w", b.Name, err)
		}
		p.views[b.ID] = view
		p.rules[b.ID] = view.rules
	}
	return p, nil
}

var ErrIgnoreReview = errors.New("workspace ignore rules need review")

// Permissions to use a particular rule set stay local to the plan. A
// downloaded rule file never silently widens the set of published files.
func (s *PlanService) reviewProjection(p *planProjection, pending *PendingBackup) (bool, error) {
	if s.ignore == nil {
		return false, nil
	}
	states, err := s.history.Snapshot()
	if err != nil {
		return false, err
	}
	state := states[s.plan.ID]
	changed := false
	for _, b := range s.plan.Bindings {
		old := state.IgnoreRules[b.ID]
		if old == "" {
			old = b.InitialIgnoreDigest
		}
		if old == p.rules[b.ID] {
			continue
		}
		changed = true
		if old != "" || (state.LastResult != nil && p.views[b.ID].project && state.LastResult.BindingFingerprints[b.ID] != "") || pending != nil {
			p.preview.Changes = append(p.preview.Changes, b.Name+": review the changed rules before publishing")
		}
	}
	var candidates []string
	if len(p.preview.Changes) > 0 {
		// Use the same installed baseline as the scan, even when history
		// still points to the snapshot before an interrupted checkout.
		for _, b := range s.plan.Bindings {
			for name := range p.views[b.ID].selected {
				if _, ok := p.previous[b.ID][name]; name != "" && !ok {
					candidates = append(candidates, b.Name+"/"+name)
				}
			}
		}
		sort.Strings(candidates)
		for _, name := range candidates[:min(len(candidates), 32)] {
			p.preview.Changes = append(p.preview.Changes, "would include: "+name)
		}
		if len(candidates) > 32 {
			p.preview.Warnings = append(p.preview.Warnings, fmt.Sprintf("Showing 32 of %d new paths. Review workspace status for the full list.", len(candidates)))
		}
	}
	var frozen string
	if pending != nil {
		frozen = pending.Result.CandidateRoot
		if len(p.preview.Changes) > 0 {
			p.preview.Warnings = append(p.preview.Warnings, "Approval allows the existing frozen snapshot to be published unchanged, even if its files now match an ignore rule.")
			index, err := workspace.Load(s.indexDir(), pending.Result.IndexID)
			if err != nil {
				return false, err
			}
			for _, b := range s.plan.Bindings {
				for name := range index[b.ID] {
					if name != "" && !p.views[b.ID].selected[name] && len(p.preview.Changes) < 32 {
						p.preview.Changes = append(p.preview.Changes, "frozen: "+b.Name+"/"+name)
					}
				}
			}
		}
	}
	encoded, err := json.Marshal([]any{s.plan.ID, p.rules, frozen, candidates})
	if err != nil {
		return false, err
	}
	p.preview.Digest = fmt.Sprintf("%x", sha256.Sum256(encoded))
	return changed, nil
}

func (s *PlanService) authorizeProjection(p *planProjection, pending *PendingBackup, approve string) error {
	changed, err := s.reviewProjection(p, pending)
	if err != nil {
		return err
	}
	if approve != "" && approve != p.preview.Digest {
		return fmt.Errorf("%w: the preview changed, run workspace ignore preview again", ErrIgnoreReview)
	}
	if !changed {
		return nil
	}
	if approve == "" && len(p.preview.Changes) > 0 {
		return fmt.Errorf("%w: run malt workspace ignore preview %s and approve its digest before publishing", ErrIgnoreReview, s.plan.Name)
	}
	return s.history.update(s.plan.ID, func(state *PlanState) { state.IgnoreRules = p.rules })
}

func (s *PlanService) inspectLast(ctx context.Context) (planProjection, *PendingBackup, error) {
	var p planProjection
	last, err := s.lastBackup()
	if err != nil {
		return p, nil, err
	}
	pending, err := s.history.Pending()
	if err != nil {
		return p, nil, err
	}
	if pending == nil {
		if err := s.resumeInstalledCheckout(last); err != nil {
			return p, nil, err
		}
	}
	index, err := workspace.Load(s.indexDir(), last.IndexID)
	if err != nil {
		return p, nil, err
	}
	p, err = s.inspect(ctx, index)
	return p, pending, err
}

func (s *PlanService) IgnorePreview(ctx context.Context) (IgnorePreview, error) {
	unlock, err := s.lockWorkspace()
	if err != nil {
		return IgnorePreview{}, err
	}
	defer unlock()
	p, pending, err := s.inspectLast(ctx)
	if err != nil {
		return IgnorePreview{}, err
	}
	_, err = s.reviewProjection(&p, pending)
	return p.preview, err
}

func (s *PlanService) IgnoreApprove(ctx context.Context, digest string) error {
	if strings.TrimSpace(digest) == "" {
		return fmt.Errorf("a preview digest is required")
	}
	unlock, err := s.lockWorkspace()
	if err != nil {
		return err
	}
	defer unlock()
	p, pending, err := s.inspectLast(ctx)
	if err != nil {
		return err
	}
	return s.authorizeProjection(&p, pending, digest)
}

func (s *PlanService) requireCurrentRules(ctx context.Context, pending *PendingBackup) error {
	if s.ignore == nil {
		return nil
	}
	p, _, err := s.inspectLast(ctx)
	if err != nil {
		return err
	}
	return s.authorizeProjection(&p, pending, "")
}

// Names that disappeared and returned during staging (notably spreadsheet
// saves) must not become published deletions. Check the actual projected
// namespace as well as the bytes read through the pinned snapshot.
func (s *PlanService) recheckSelection(ctx context.Context, prev workspace.Index, p planProjection) error {
	if s.ignore == nil {
		return nil
	}
	now, err := s.inspect(ctx, prev)
	if err != nil {
		return err
	}
	for id, view := range p.views {
		if now.rules[id] != view.rules || !maps.Equal(view.selected, now.views[id].selected) {
			return fmt.Errorf("%w: workspace paths or ignore rules changed during staging, rescan", workspace.ErrUnstable)
		}
	}
	return nil
}
