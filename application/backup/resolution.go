package backup

import (
	"fmt"
	"time"

	"github.com/dewebprotocol/malt-client/bucketsync"
)

// Journal the selected parent before changing the branch ref. For a mixed
// working tree, deliberately leave the old index and fingerprints unset.
// Every binding must be staged again, even if it matches the pre-merge tree.
// The user can fix a staging failure and retry against this same parent.
func (s *PlanService) resolveStash(stash bucketsync.Stash, head bucketsync.Head, installed *Result) error {
	if installed == nil {
		installed = &Result{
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
		if p.Resolution.IndexID != "" {
			state.LastCheckedAt = p.Resolution.CompletedAt
			state.LastSuccessAt = p.Resolution.CompletedAt
			state.LastError = ""
			state.FailureCount = 0
			state.AttemptActive = false
		}
		h.Plans[s.plan.ID] = state
		h.Pending = nil
		h.Conflict = nil
		return nil
	})
	if err != nil {
		return err
	}
	return s.cleanPublication()
}
