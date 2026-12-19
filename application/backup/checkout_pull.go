package backup

import (
	"context"
	"fmt"
	"time"

	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/policy"
	"github.com/dewebprotocol/malt-client/workspace"
)

// Pull refreshes the tracking refs and checks out the selected branch. Unlike
// Sync, this operation cannot stage local edits or retry a pending Push.
func (s *PlanService) Pull(ctx context.Context) (*Result, error) {
	return s.pull(ctx, nil)
}

// Checkout installs an exact, previously fetched branch tip. The caller must
// supply the whole Head, including its revision even for a repeated Root.
func (s *PlanService) Checkout(ctx context.Context, expected bucketsync.Head) (*Result, error) {
	if expected.CommitID == "" || expected.Root == "" || expected.Revision == 0 {
		return nil, fmt.Errorf("checkout requires a complete non-empty branch head")
	}
	return s.pull(ctx, &expected)
}

func (s *PlanService) allowPull() error {
	if s.Policy().Pull == "never" {
		return fmt.Errorf("%w: profile %q disables pull", policy.ErrForbidden, s.policy.Name)
	}
	return nil
}

func (s *PlanService) pull(ctx context.Context, expected *bucketsync.Head) (*Result, error) {
	if err := s.allowPull(); err != nil {
		return nil, err
	}
	unlock, err := s.lockWorkspace()
	if err != nil {
		return nil, err
	}
	defer unlock()
	var refs bucketsync.Workspace
	if expected == nil {
		refs, err = s.sync.Observe(ctx)
	} else {
		refs, err = s.sync.Status()
	}
	if err != nil {
		return nil, err
	}
	if expected != nil && *expected != refs.Remote {
		return nil, fmt.Errorf("%w: checkout target differs from the last fetched branch head", ErrBackupConflict)
	}
	return s.pullLocked(ctx, refs)
}

func (s *PlanService) pullLocked(ctx context.Context, refs bucketsync.Workspace) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(s.plan.Bindings) == 0 {
		return nil, fmt.Errorf("checkout requires a bound workspace")
	}
	if err := (installer{planID: s.plan.ID}).recoverInstallTransaction(s.syncTransactionPath()); err != nil {
		return nil, err
	}
	pending, err := s.history.Pending()
	if err != nil {
		return nil, err
	}
	if pending != nil {
		// A keep-remote resolution may have moved the base immediately
		// before shutdown. Finish only the journaled local transition.
		recovered, err := s.recoverResolution(pending)
		if err != nil {
			return nil, err
		}
		if !recovered {
			return nil, ErrPendingWorkspace
		}
	}
	if len(refs.Stashes) != 0 {
		return nil, ErrPendingWorkspace
	}
	last, err := s.lastBackup()
	if err != nil {
		return nil, err
	}
	manifest, err := s.manifestFingerprint()
	if err != nil {
		return nil, err
	}
	if err := s.prepareCheckout(last, manifest); err != nil {
		return nil, err
	}
	if last.ForceSnapshot || last.ManifestFingerprint != "" && last.ManifestFingerprint != manifest {
		return nil, fmt.Errorf("%w: the workspace has unpublished changes", ErrBackupConflict)
	}
	if !last.CheckoutPending && last.LocalRoot != refs.Base.Root {
		return nil, fmt.Errorf("%w: the installed tree does not match the local edit base", ErrBackupConflict)
	}
	result := &Result{
		PlanID: s.plan.ID, PlanName: s.plan.Name, Branch: s.plan.Branch, Source: s.plan.ID, Profile: s.profile(),
		ManifestFingerprint: manifest, LocalRoot: last.LocalRoot, LocalCommit: last.LocalCommit, Base: refs.Base,
		IndexID: last.IndexID, Skipped: true, CompletedAt: time.Now().UTC(),
	}
	if last.CheckoutPending {
		result = last
		result.resumeCheckout()
	} else if last.CandidateRoot == last.LocalRoot {
		result.CandidateRoot = last.CandidateRoot
	}
	if refs.Remote == (bucketsync.Head{}) {
		if result.LocalRoot != "" || result.CheckoutPending {
			return nil, fmt.Errorf("%w: the remote branch no longer has a head", ErrBackupConflict)
		}
		if err := s.requireCleanCheckout(ctx, result); err != nil {
			return nil, err
		}
		// An unborn branch has no installed manifest. Leave the first
		// explicit commit of an empty directory eligible for publication.
		result.ManifestFingerprint = ""
		return result, s.history.RecordResult(s.plan.ID, *result)
	}
	return s.checkoutObserved(ctx, result, refs, true)
}

// The caller never publishes, so a dirty tree has no durable local commit
// to fall back to. Compare against the last installed index, then retain
// the live fingerprints for the installer's second check after download.
func (s *PlanService) requireCleanCheckout(ctx context.Context, result *Result) error {
	previous, err := workspace.Load(s.indexDir(), result.IndexID)
	if err != nil {
		return err
	}
	view, err := s.inspect(ctx, previous)
	if err != nil {
		return err
	}
	fingerprints, live, err := s.scan(ctx, view)
	if err != nil {
		return err
	}
	if err := s.recheckSelection(ctx, previous, view); err != nil {
		return err
	}
	for _, b := range s.plan.Bindings {
		tree := live[b.ID]
		if result.LocalRoot == "" && result.IndexID == "" && len(tree) == 1 && tree[""].Mode.IsDir() {
			continue // only the binding directory exists
		}
		if !previous[b.ID].Equal(tree, s.plan.Plain()) {
			return fmt.Errorf("%w: local changes in %s prevent checkout", ErrBackupConflict, b.Name)
		}
	}
	result.BindingFingerprints = fingerprints
	result.SourceFingerprint = combinedFingerprint(fingerprints)
	return nil
}
