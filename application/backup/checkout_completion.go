package backup

import (
	"fmt"
	"time"

	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/workspace"
)

// A concurrent publication can advance the observed Head even if our own
// commit fast-forwarded. Both cases need a checkout against the frozen tree.
func needsCheckout(push bucketsync.PushOutcome) bool {
	remote := push.Workspace.Remote
	return push.Result.Status == "merged" || (push.Result.Status == "fast_forward" &&
		remote.Revision > push.Result.Head.Revision && remote.Root != push.Result.Candidate.Root)
}

// Keep the publication's identity for recovery, never reuse its old
// observation in place of the selected checkout target.
func (r *Result) resumeCheckout() {
	r.Push.Observed, r.Push.FetchError = nil, ""
	r.RetriedPending, r.Skipped = false, true
	r.ChangedBindings = nil
	r.CompletedAt = time.Now().UTC()
}

// checkoutCompletion is stored with the filesystem transaction. It records
// the verified incoming index, excluding retained local changes.
type checkoutCompletion struct {
	preserveEdits       bool              // planning only
	BucketID            string            `json:"bucket_id"`
	Branch              string            `json:"branch"`
	Profile             string            `json:"profile"`
	ManifestFingerprint string            `json:"manifest_fingerprint"`
	CandidateRoot       string            `json:"candidate_root"`
	CandidateID         string            `json:"candidate_id"`
	Target              bucketsync.Head   `json:"target"`
	IndexID             string            `json:"index_id"`
	Fingerprints        map[string]string `json:"fingerprints"`
}

// A pending publication can only be reconciled on the working tree that
// produced the signed candidate. An interrupted ordinary pull may also have
// installed a newer tree than the one in history.
func (s *PlanService) prepareCheckout(last *Result, manifest string) error {
	if last.CheckoutPending && (!s.plan.Plain() || last.IndexID == "" || last.LocalRoot == "" || last.LocalRoot != last.CandidateRoot ||
		!needsCheckout(last.Push) || last.Push.Result.Candidate.Root != last.LocalRoot ||
		last.Push.Workspace.BucketID != s.plan.BucketID || last.ManifestFingerprint != manifest ||
		last.PlanID != s.plan.ID || last.Branch != s.plan.Branch) {
		return fmt.Errorf("%w: pending checkout does not match this workspace", ErrPendingWorkspace)
	}
	return s.resumeInstalledCheckout(last)
}

// Never infer an interrupted checkout from file contents. A user may have
// reverted a received edit or removed a received file after installation.
func (s *PlanService) resumeInstalledCheckout(last *Result) error {
	tx, ok, err := readInstallTransaction(s.syncTransactionPath() + ".installed")
	if err != nil || !ok {
		return err
	}
	if err := validateInstallTransaction(tx); err != nil {
		return err
	}
	if tx.PlanID != s.plan.ID || tx.State != installStateCommitted || len(tx.Entries) != len(s.plan.Bindings) {
		return fmt.Errorf("unexpected completed checkout for plan %s", s.plan.Name)
	}
	manifest, err := s.manifestFingerprint()
	if err != nil {
		return err
	}
	record := tx.Entries[0].Completion
	if record == nil || record.BucketID != s.plan.BucketID || record.Branch != s.plan.Branch || record.Profile != s.profile() ||
		record.ManifestFingerprint != manifest || record.IndexID == "" ||
		record.Target.CommitID == "" || record.Target.Revision == 0 || record.Target.Root == "" {
		return fmt.Errorf("completed checkout does not match the selected workspace")
	}
	if !last.CheckoutPending && last.IndexID == record.IndexID && last.LocalRoot == record.Target.Root && last.LocalCommit == record.Target.CommitID {
		// History can commit just before a crash prevents marker cleanup.
		// Never let a completed transaction shadow the next publication.
		return removeInstallTransaction(s.syncTransactionPath() + ".installed")
	}
	if last.CheckoutPending && (record.CandidateID != last.Push.Result.Candidate.ID || record.CandidateRoot != last.CandidateRoot) {
		return fmt.Errorf("completed checkout does not match the pending publication")
	}
	index, err := workspace.Load(s.indexDir(), record.IndexID)
	if err != nil {
		return err
	}
	for i, b := range s.plan.Bindings {
		entry := tx.Entries[i]
		if entry.Destination != b.Source || entry.Name != b.Name || record.Fingerprints[b.ID] == "" || index[b.ID] == nil {
			return fmt.Errorf("completed checkout lacks the installed binding %q", b.Name)
		}
	}
	if !last.CheckoutPending {
		*last = Result{PlanID: s.plan.ID, PlanName: s.plan.Name, Branch: s.plan.Branch,
			Source: s.plan.ID, Profile: s.profile(), ManifestFingerprint: manifest, CheckoutPending: true}
	}
	last.LocalRoot, last.LocalCommit = record.Target.Root, record.Target.CommitID
	last.IndexID = record.IndexID
	last.BindingFingerprints = record.Fingerprints
	last.SourceFingerprint = combinedFingerprint(record.Fingerprints)
	return nil
}
