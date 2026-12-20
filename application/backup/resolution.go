package backup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"time"

	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/workspace"
)

// Freeze the union of tracked paths before exposing any merge inputs to
// the editor. A peer's tracked addition must survive a local ignore rule,
// but a scratch file created during manual resolution has no such exemption.
// This index determines tracking only. ForceSnapshot always stages the result.
func (s *PlanService) mergeParentIndex(ctx context.Context, dir string) (string, error) {
	if s.ignore == nil {
		return "", nil
	}
	tree, err := s.trackedIndex()
	if err != nil {
		return "", err
	}
	for _, binding := range s.plan.Bindings {
		root, _, err := openPinnedSource(filepath.Join(dir, safeID(binding.ID), "remote"))
		if err != nil {
			return "", err
		}
		_, remote, err := indexTree(ctx, root, filepath.Base(binding.Source), s.plan.Plain())
		if err = errors.Join(err, root.Close()); err != nil {
			return "", err
		}
		maps.Copy(remote, tree[binding.ID])
		tree[binding.ID] = remote
	}
	return tree.Save(s.indexDir())
}

// Retain only paths present in the staged result. A deleted directory may
// survive on disk solely for ignored children, so do not infer membership
// from either the parent union or the live tree. Only manual merges have
// editable inputs and need the extra parent membership check.
func (s *PlanService) mergedIndex(ctx context.Context, entries []installTransactionEntry, manual *ConflictCheckout) (string, error) {
	if s.ignore == nil {
		return "", nil
	}
	var parents workspace.Index
	if manual != nil {
		if manual.ParentIndexID == "" {
			return "", fmt.Errorf("manual merge requires the parent tracking index")
		}
		var err error
		parents, err = workspace.Load(s.indexDir(), manual.ParentIndexID)
		if err != nil {
			return "", err
		}
	}
	staged := make(map[string]string, len(entries))
	for _, entry := range entries {
		staged[entry.Destination] = entry.Next
	}
	result := make(workspace.Index)
	for _, binding := range s.plan.Bindings {
		source := staged[binding.Source]
		var include func(string) bool
		if manual != nil {
			if source == "" {
				// Already installed, as verified by sameWorkingTree.
				source = filepath.Join(manual.Path, safeID(binding.ID), "merged")
			}
			include = func(name string) bool {
				_, tracked := parents[binding.ID][name]
				return tracked
			}
		}
		if source == "" {
			return "", fmt.Errorf("missing merged tree for %s", binding.Name)
		}
		root, _, err := openPinnedSource(source)
		if err != nil {
			return "", err
		}
		_, result[binding.ID], err = indexSelection(ctx, root, filepath.Base(binding.Source), s.plan.Plain(), include)
		if err = errors.Join(err, root.Close()); err != nil {
			return "", err
		}
	}
	return result.Save(s.indexDir())
}

// Journal the selected parent before changing the branch ref. A mixed
// tree must be staged again even if it matches the pre-merge tree.
func (s *PlanService) resolveStash(stash bucketsync.Stash, head bucketsync.Head, installed *Result, mixed string) error {
	if installed == nil {
		installed = &Result{
			IndexID: mixed, ForceSnapshot: true,
			PlanID: s.plan.ID, PlanName: s.plan.Name, Branch: s.plan.Branch,
			Profile: s.profile(), Source: s.plan.ID, LocalRoot: head.Root, LocalCommit: head.CommitID,
			CompletedAt: time.Now().UTC(),
		}
	}
	installed.Base = head
	if err := s.history.mutate(func(h *historyFile) error {
		pending := h.Pending
		if pending == nil || pending.PlanID != s.plan.ID || pending.BucketID != s.plan.BucketID ||
			pending.StashID != stash.ID || pending.Result.CandidateRoot != stash.CandidateRoot {
			return fmt.Errorf("pending backup does not match the selected conflict")
		}
		if installed.ForceSnapshot && installed.IndexID == "" && s.ignore != nil {
			installed.IndexID = pending.Result.IndexID
		}
		pending.Resolution = installed
		return nil
	}); err != nil {
		return err
	}
	if _, err := s.sync.ResolveBranched(stash.ID, stash.CandidateRoot, head); err != nil {
		return err
	}
	return s.completeResolution(stash.ID, head)
}

// As long as the original stash exists, the ordinary conflict flow still
// owns it. A missing stash may finish only the exact recorded transition.
func (s *PlanService) recoverResolution(pending *PendingBackup) (bool, error) {
	if pending.Resolution == nil {
		return false, nil
	}
	refs, err := s.sync.Status()
	if err != nil {
		return false, err
	}
	for _, stash := range refs.Stashes {
		if stash.ID == pending.StashID {
			return false, nil
		}
	}
	if len(refs.Stashes) != 0 || refs.Base != pending.Resolution.Base {
		return false, fmt.Errorf("%w: conflict resolution no longer matches the local branch", ErrPendingWorkspace)
	}
	return true, s.completeResolution(pending.StashID, refs.Base)
}

func (s *PlanService) completeResolution(stashID string, head bucketsync.Head) error {
	var completed PendingBackup
	err := s.history.mutate(func(h *historyFile) error {
		p := h.Pending
		if p == nil || p.PlanID != s.plan.ID || p.BucketID != s.plan.BucketID || p.StashID != stashID || p.Resolution == nil ||
			p.Resolution.Base != head || p.Resolution.LocalRoot != head.Root || p.Resolution.LocalCommit != head.CommitID ||
			p.Resolution.PlanID != s.plan.ID || p.Resolution.Profile != s.profile() || p.Resolution.Branch != s.plan.Branch {
			return fmt.Errorf("mismatched workspace resolution")
		}
		state := h.Plans[s.plan.ID]
		state.Name = s.plan.ID
		state.LastResult = p.Resolution
		if p.Resolution.IndexID != "" && !p.Resolution.ForceSnapshot {
			state.LastCheckedAt = p.Resolution.CompletedAt
			state.LastSuccessAt = p.Resolution.CompletedAt
			state.LastError = ""
			state.FailureCount = 0
			state.AttemptActive = false
		}
		h.Plans[s.plan.ID] = state
		completed = *p
		h.Pending = nil
		h.Conflict = nil
		return nil
	})
	if err != nil {
		return err
	}
	return s.finishPublication(completed)
}
