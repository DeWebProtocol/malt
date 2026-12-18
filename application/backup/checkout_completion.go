package backup

import (
	"fmt"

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

// checkoutCompletion is stored with the filesystem transaction. It records
// the verified incoming index, excluding retained local changes.
type checkoutCompletion struct {
	CandidateRoot string            `json:"candidate_root"`
	CandidateID   string            `json:"candidate_id"`
	Target        bucketsync.Head   `json:"target"`
	IndexID       string            `json:"index_id"`
	Fingerprints  map[string]string `json:"fingerprints"`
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
	if tx.PlanID != s.plan.ID || tx.State != installStateCommitted || len(tx.Entries) != 1 || len(s.plan.Bindings) != 1 {
		return fmt.Errorf("unexpected completed checkout for plan %s", s.plan.Name)
	}
	b := s.plan.Bindings[0]
	entry := tx.Entries[0]
	record := entry.Completion
	if !last.CheckoutPending {
		// History can commit just before a crash prevents marker cleanup.
		// Never let a completed transaction shadow the next publication.
		return removeInstallTransaction(s.syncTransactionPath() + ".installed")
	}
	if record == nil || entry.Destination != b.Source || entry.Name != b.Name || record.CandidateID != last.Push.Result.Candidate.ID ||
		record.CandidateRoot != last.CandidateRoot || record.IndexID == "" || record.Fingerprints[b.ID] == "" ||
		record.Target.CommitID == "" || record.Target.Revision == 0 || record.Target.Root == "" {
		return fmt.Errorf("completed checkout does not match the pending publication")
	}
	index, err := workspace.Load(s.indexDir(), record.IndexID)
	if err != nil {
		return err
	}
	if index[b.ID] == nil {
		return fmt.Errorf("completed checkout lacks the installed binding")
	}
	last.LocalRoot, last.LocalCommit = record.Target.Root, record.Target.CommitID
	last.IndexID = record.IndexID
	last.BindingFingerprints = record.Fingerprints
	last.SourceFingerprint = combinedFingerprint(record.Fingerprints)
	return nil
}
