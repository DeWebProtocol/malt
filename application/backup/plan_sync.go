package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/policy"
	idx "github.com/dewebprotocol/malt-client/workspace"
	cid "github.com/ipfs/go-cid"
)

type SyncOptions struct {
	MergeConflicts   bool
	ExpectedConflict string
	Watch            bool
}

// Sync preserves local changes before pulling. It leaves same-binding
// conflicts unresolved until the caller explicitly elects to merge them.
func (s *PlanService) Sync(ctx context.Context, message string) (*Result, error) {
	return s.SyncWithOptions(ctx, message, SyncOptions{})
}

// SyncWithOptions preserves and pushes local changes, optionally performs a
// conservative plaintext three-way merge for a branched candidate, and then
// installs only a locally accepted final branch root.
func (s *PlanService) SyncWithOptions(ctx context.Context, message string, opts SyncOptions) (*Result, error) {
	if opts.Watch && (opts.MergeConflicts || opts.ExpectedConflict != "") {
		return nil, fmt.Errorf("watch does not accept an explicit conflict override")
	}
	// A confirmed retry may only reconcile the selected conflict. Running
	// sync first could publish new edits if another process resolved it.
	if opts.ExpectedConflict != "" {
		return s.Merge(ctx, opts.ExpectedConflict, message)
	}
	profile := s.Policy()
	if !profile.CanPublish() && !opts.MergeConflicts && profile.Pull != "never" {
		return s.Pull(ctx)
	}
	if err := s.allowPublish(); err != nil {
		return nil, err
	}
	if err := s.allowPull(); err != nil {
		return nil, fmt.Errorf("%w, use backup to publish only", err)
	}
	if opts.Watch && (profile.Pull != "auto" || profile.Push != "on-commit" || profile.Commit == "manual") {
		return nil, fmt.Errorf("%w: profile %q does not allow automatic two-way sync", policy.ErrForbidden, profile.Name)
	}
	unlock, err := s.lockWorkspace()
	if err != nil {
		return nil, err
	}
	defer unlock()
	result, err := s.syncLocked(ctx, message, syncBackup)
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		return result, err
	}
	// A branch is already durable. Never replay the failed push on the
	// latest tip. Reconcile only this recorded three-way input.
	if opts.Watch && conflict.Push.Result.Status != "branched" {
		return result, err
	}
	refs, trustErr := s.syncObservation(ctx, result)
	if trustErr != nil {
		return result, errors.Join(err, trustErr)
	}
	root, trustErr := s.checkObservedRoot(refs, cid.Undef)
	if trustErr != nil {
		return result, trustErr
	}
	if !opts.MergeConflicts && (!opts.Watch || profile.Conflict != "merge") {
		conflict.ConflictVersion = s.conflictVersion(refs)
		return result, err
	}
	if mergeErr := s.mergeBranchedCandidate(ctx, refs, root); mergeErr != nil {
		return result, mergeErr
	}
	return s.syncLocked(ctx, message, syncBackup)
}

// A fresh Push already checked and saved the Bucket snapshot. A conflict
// recovered from history needs a new observation, even after a prior error.
func (s *PlanService) syncObservation(ctx context.Context, result *Result) (bucketsync.Workspace, error) {
	if result != nil && !result.ReconciledPending {
		if result.Push.Observed != nil {
			return *result.Push.Observed, nil
		}
		if result.Push.FetchError != "" {
			return bucketsync.Workspace{}, fmt.Errorf("push acknowledged, refresh Bucket refs on the next sync: %s", result.Push.FetchError)
		}
	}
	return s.sync.Observe(ctx)
}

// Foreground and background sync share the same operation lease and fetch
// semantics. Only checkout can advance to a newly observed remote version.
func (s *PlanService) syncLocked(ctx context.Context, message string, mode backupMode) (*Result, error) {
	if mode == syncBackup && idx.IdlePoll(ctx, s.plan.ID) {
		if result, err := s.pollUnchanged(ctx); result != nil || err != nil {
			return result, err
		}
	}
	result, err := s.backupLocked(ctx, message, mode)
	if err != nil {
		// A failed scan, trust check or signature cannot suppress discovery of
		// other branches. A published conflict is handled by syncObservation.
		var conflict *ConflictError
		if s.Policy().Observes() && (!errors.As(err, &conflict) || conflict.Push.Result.Status != "branched") && ctx.Err() == nil {
			_, fetchErr := s.fetchLocked(ctx)
			err = errors.Join(err, fetchErr)
		}
		return result, err
	}
	workspace, err := s.syncObservation(ctx, result)
	if err != nil {
		return result, err
	}
	if len(workspace.Stashes) != 0 {
		return result, ErrPendingWorkspace
	}
	return s.checkoutObserved(ctx, result, workspace, false)
}

// checkoutObserved is shared by sync and pull. Only a successfully installed
// or already identical accepted tree may become the new edit base.
func (s *PlanService) checkoutObserved(ctx context.Context, result *Result, workspace bucketsync.Workspace, readOnly bool) (*Result, error) {
	localCandidate, err := rootCID(result.CandidateRoot)
	if err != nil {
		return result, err
	}
	root, err := s.checkObservedRoot(workspace, localCandidate)
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	checkoutPending := result.CheckoutPending
	install := root.String() != result.LocalRoot
	// Sync already scanned and preserved local changes. Read-only pulls
	// need their own scan. For a pending checkout, only plain workspaces
	// can carry late edits across a second install.
	if (readOnly && !checkoutPending) || (install && checkoutPending && !s.plan.Plain()) {
		if err := s.requireCleanCheckout(ctx, result); err != nil {
			return result, err
		}
	}
	if install {
		result.Skipped = false
		if err := s.installSync(ctx, root, workspace.Remote, result); err != nil {
			return result, err
		}
	}
	// Every install retains its verified index until both metadata updates
	// commit. The next run can then distinguish a late edit from a fresh pull.
	if !workspace.Initialized || workspace.Base != workspace.Remote {
		if err := s.sync.AdvanceBase(workspace.Base, workspace.Remote); err != nil {
			return result, err
		}
	}
	if checkoutPending || install || result.Skipped {
		result.LocalCommit = workspace.Remote.CommitID
		result.CheckoutPending = false
		if err := s.history.RecordResult(s.plan.ID, *result); err != nil {
			return result, err
		}
	}
	if checkoutPending || install {
		if err := removeInstallTransaction(s.syncTransactionPath() + ".installed"); err != nil {
			return result, err
		}
	}
	// A merged checkout can deliberately leave later edits for the next scan.
	if !result.RetriedPending && !checkoutPending {
		idx.Scanned(ctx, s.plan.ID)
	}
	return result, nil
}

func (s *PlanService) installSync(ctx context.Context, root cid.Cid, target bucketsync.Head, result *Result) error {
	indexID := result.IndexID
	completion := &checkoutCompletion{
		BucketID: s.plan.BucketID, Branch: s.plan.Branch, Profile: s.profile(), ManifestFingerprint: result.ManifestFingerprint,
		Target: target, preserveEdits: result.CheckoutPending && s.plan.Plain(),
	}
	if result.CheckoutPending && needsCheckout(result.Push) {
		completion.CandidateRoot, completion.CandidateID = result.CandidateRoot, result.Push.Result.Candidate.ID
	}
	fingerprints, err := s.installBindings(ctx, root, result.BindingFingerprints, &indexID, completion)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	result.LocalRoot = root.String()
	result.IndexID = indexID
	result.PlanID, result.PlanName, result.Branch = s.plan.ID, s.plan.Name, s.plan.Branch
	result.Source = s.plan.ID
	result.SourceFingerprint = combinedFingerprint(fingerprints)
	result.BindingFingerprints = fingerprints
	result.CompletedAt = now
	return nil
}

func (s *PlanService) mergeBranchedCandidate(ctx context.Context, workspace bucketsync.Workspace, remoteRoot cid.Cid) (resultErr error) {
	if existing, err := s.history.Conflict(); err != nil {
		return err
	} else if existing != nil {
		return &ManualMergeError{Checkout: *existing}
	}
	if workspace.Remote.Root != remoteRoot.String() {
		return fmt.Errorf("accepted conflict root %s is not the latest observed branch root %s", remoteRoot, workspace.Remote.Root)
	}
	var stash *bucketsync.Stash
	for i := range workspace.Stashes {
		if workspace.Stashes[i].Status != "branched" {
			continue
		}
		if stash != nil {
			return fmt.Errorf("plan %s has multiple unresolved conflict stashes", s.plan.Name)
		}
		value := workspace.Stashes[i]
		stash = &value
	}
	if stash == nil {
		return fmt.Errorf("plan %s has no branched candidate to merge", s.plan.Name)
	}
	localRoot, err := cid.Parse(stash.CandidateRoot)
	if err != nil {
		return err
	}
	baseRoot, err := rootCID(stash.Base.Root)
	if err != nil {
		return err
	}
	remote, base, err := s.mergeInputs(ctx, remoteRoot, baseRoot)
	if err != nil {
		return err
	}
	local, err := s.loadDataset(ctx, localRoot)
	if err != nil {
		return err
	}
	if err := validateDatasetForPlan(local.manifest, s.plan); err != nil {
		return fmt.Errorf("%w: local commit bindings changed: %w", ErrBackupConflict, err)
	}
	conflictRoot := s.lockPath + ".conflicts"
	if err := os.MkdirAll(conflictRoot, 0o700); err != nil {
		return err
	}
	checkoutTemp, err := os.MkdirTemp(conflictRoot, ".checkout-*")
	if err != nil {
		return err
	}
	keepCheckoutTemp := false
	defer func() {
		if !keepCheckoutTemp {
			_ = os.RemoveAll(checkoutTemp)
		}
	}()

	entries := make([]installTransactionEntry, 0, len(s.plan.Bindings))
	cleanupEntries := true
	defer func() {
		if cleanupEntries {
			resultErr = errors.Join(resultErr, cleanupInstallError(nil, entries))
		}
	}()
	bindingConflicts := make([]BindingConflict, 0)
	for _, binding := range s.plan.Bindings {
		versions := filepath.Join(checkoutTemp, safeID(binding.ID))
		basePath := filepath.Join(versions, "base")
		localPath := filepath.Join(versions, "local")
		remotePath := filepath.Join(versions, "remote")
		mergedPath := filepath.Join(versions, "merged")
		if err := os.MkdirAll(versions, 0o700); err != nil {
			return err
		}
		if err := s.restoreBindingVersion(ctx, base, binding, basePath); err != nil {
			return err
		}
		if err := s.restoreBindingVersion(ctx, local, binding, localPath); err != nil {
			return err
		}
		if err := s.restoreBindingVersion(ctx, remote, binding, remotePath); err != nil {
			return err
		}
		// Preserve every independent change in the editable checkout, even
		// when another path or another binding needs a manual decision.
		conflicts, err := mergeForResolution(ctx, basePath, localPath, remotePath, mergedPath)
		if err != nil {
			return fmt.Errorf("merge binding %s: %w", binding.Name, err)
		}
		entry, err := prepareInstallEntry(binding.Name, binding.Source, ".malt-sync-")
		if err != nil {
			return err
		}
		expectedFingerprint, err := s.liveFingerprint(ctx, binding.Source)
		if err != nil {
			return cleanupInstallError(err, []installTransactionEntry{entry})
		}
		unchanged, err := s.sameWorkingTree(ctx, binding.Source, localPath)
		if err != nil {
			return cleanupInstallError(err, []installTransactionEntry{entry})
		}

		entry.ExpectedFingerprint = expectedFingerprint
		entry.Plain = s.plan.Plain()
		entry.HadCurrent = true
		entries = append(entries, entry)
		if !unchanged {
			bindingConflicts = append(bindingConflicts, BindingConflict{
				BindingID: binding.ID, BindingName: binding.Name,
				Paths: []string{"<working tree changed after the local snapshot>"},
			})
			continue
		}
		if len(conflicts) != 0 {
			bindingConflicts = append(bindingConflicts, BindingConflict{
				BindingID: binding.ID, BindingName: binding.Name, Paths: conflicts,
			})
		}
	}
	if len(bindingConflicts) != 0 {
		parents, err := s.mergeParentIndex(ctx, checkoutTemp)
		if err != nil {
			return err
		}
		if err := cleanupInstallStaging(entries); err != nil {
			return fmt.Errorf("clean prepared conflict installation: %w", err)
		}
		cleanupEntries = false
		checkoutPath := filepath.Join(conflictRoot, safeID(stash.ID))
		if _, err := os.Lstat(checkoutPath); err == nil {
			return fmt.Errorf("conflict checkout path already exists: %s", checkoutPath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(checkoutTemp, checkoutPath); err != nil {
			return err
		}
		keepCheckoutTemp = true
		checkout := ConflictCheckout{
			PlanID: s.plan.ID, StashID: stash.ID, Branch: stash.Branch,
			BaseRoot: stash.Base.Root, LocalRoot: stash.CandidateRoot, RemoteRoot: remoteRoot.String(), RemoteHead: workspace.Remote,
			ParentIndexID: parents, Path: checkoutPath, Bindings: bindingConflicts, CreatedAt: time.Now().UTC(),
		}
		if err := s.history.SetConflictCheckout(checkout); err != nil {
			_ = os.RemoveAll(checkoutPath)
			keepCheckoutTemp = false
			return err
		}
		return &ManualMergeError{Checkout: checkout}
	}
	for i, binding := range s.plan.Bindings {
		merged := filepath.Join(checkoutTemp, safeID(binding.ID), "merged")
		if err := copyPlaintextTree(ctx, merged, entries[i].Next); err != nil {
			return fmt.Errorf("prepare merged binding %s: %w", binding.Name, err)
		}
	}
	mixed, err := s.mergedIndex(ctx, entries, nil)
	if err != nil {
		return err
	}
	cleanupEntries = false
	if err := s.installAccepted(ctx, remoteRoot, s.syncTransactionPath(), entries); err != nil {
		return err
	}
	return s.resolveStash(*stash, workspace.Remote, nil, mixed)
}

// Rebuilding a manifest from this device's bindings is safe only if it
// accounts for the entire target. Keep the conflict intact on a mismatch.
func (s *PlanService) mergeInputs(ctx context.Context, root, baseRoot cid.Cid) (*PlanDataset, *PlanDataset, error) {
	remote, err := s.loadDataset(ctx, root)
	if err != nil {
		return nil, nil, err
	}
	if err := validateDatasetIdentity(remote.manifest, s.plan); err != nil {
		return nil, nil, err
	}
	if err := validateBindingCoverage(planManifestFromDataset(remote.manifest), s.plan); err != nil {
		return nil, nil, fmt.Errorf("%w: cannot reconcile all remote bindings: %w", ErrBackupConflict, err)
	}
	var base *PlanDataset
	if baseRoot.Defined() {
		base, err = s.loadDataset(ctx, baseRoot)
		if err != nil {
			return nil, nil, err
		}
		if err := validateDatasetIdentity(base.manifest, s.plan); err != nil {
			return nil, nil, err
		}
		for _, b := range base.manifest.Bindings {
			if !hasManifestBinding(remote, b.ID) {
				return nil, nil, fmt.Errorf("%w: binding %q disappeared from the remote manifest", ErrBackupConflict, b.Name)
			}
		}
	}
	return remote, base, nil
}

func hasManifestBinding(dataset *PlanDataset, id string) bool {
	if dataset != nil {
		for _, b := range dataset.manifest.Bindings {
			if b.ID == id {
				return true
			}
		}
	}
	return false
}

func (s *PlanService) restoreBindingVersion(ctx context.Context, dataset *PlanDataset, binding Binding, destination string) error {
	// A local addition can be absent from both ancestor and remote manifests.
	// Never treat a missing object referenced by a manifest as an empty tree.
	if !hasManifestBinding(dataset, binding.ID) {
		return os.MkdirAll(destination, 0o700)
	}
	if err := s.filesystem.RestoreBinding(ctx, dataset, binding.ID, destination, s.keyResolver()); err != nil {
		return fmt.Errorf("restore filesystem binding %s at %s: %w", binding.Name, dataset.root, err)
	}
	return nil
}

type ManualMergeError struct {
	Checkout ConflictCheckout
}

func (e *ManualMergeError) Error() string {
	return fmt.Sprintf(
		"plan %s has plaintext conflicts checked out at %s. Edit each binding's merged tree, review `malt conflict list` and run `malt conflict resolve %s --manual --expect <conflict_version>`",
		e.Checkout.PlanID, e.Checkout.Path, e.Checkout.PlanID,
	)
}

func (e *ManualMergeError) Unwrap() error { return ErrBackupConflict }

type ConflictStatus struct {
	ConflictVersion string             `json:"conflict_version,omitempty"`
	Remote          bucketsync.Head    `json:"remote"`
	RemoteConflicts []string           `json:"remote_conflict_branches,omitempty"`
	PlanID          string             `json:"plan_id"`
	PlanName        string             `json:"plan_name"`
	BucketID        string             `json:"bucket_id"`
	Branch          string             `json:"branch"`
	Stashes         []bucketsync.Stash `json:"stashes,omitempty"`
	Checkout        *ConflictCheckout  `json:"checkout,omitempty"`
}

func (s *PlanService) ConflictStatus() (ConflictStatus, error) {
	unlock, err := s.lockWorkspace()
	if err != nil {
		return ConflictStatus{}, err
	}
	defer unlock()
	workspace, err := s.sync.Status()
	if err != nil {
		return ConflictStatus{}, err
	}
	status := ConflictStatus{
		ConflictVersion: s.conflictVersion(workspace), Remote: workspace.Remote,
		RemoteConflicts: workspace.RemoteConflicts(),
		PlanID:          s.plan.ID, PlanName: s.plan.Name, BucketID: s.plan.BucketID, Branch: s.plan.Branch,
	}
	for _, stash := range workspace.Stashes {
		if stash.Status == "branched" {
			status.Stashes = append(status.Stashes, stash)
		}
	}
	checkout, err := s.history.Conflict()
	if err != nil {
		return ConflictStatus{}, err
	}
	status.Checkout = checkout
	return status, nil
}

// A confirmation belongs to a single preserved candidate and the selected
// branch tip. Changing another branch in the Bucket does not invalidate it.
// This is a comparison token, never proof of local trust or authorization.
func (s *PlanService) conflictVersion(refs bucketsync.Workspace) string {
	if len(refs.Stashes) != 1 || refs.Stashes[0].Status != "branched" {
		return ""
	}
	stash, head := refs.Stashes[0], refs.Remote
	if stash.ID == "" || stash.CandidateRoot == "" || head.CommitID == "" || head.Root == "" || head.Revision == 0 {
		return ""
	}
	return combinedFingerprint(map[string]string{
		"plan": s.plan.ID, "bucket": s.plan.BucketID, "branch": s.plan.Branch,
		"stash": stash.ID, "candidate": stash.CandidateRoot,
		"commit": head.CommitID, "root": head.Root, "revision": strconv.FormatUint(head.Revision, 10),
	})
}

// Call under lockWorkspace. Reject stale local choices before contacting the
// remote, then refresh and check again before using any mutation path.
func (s *PlanService) selectedConflict(ctx context.Context, expected string) (bucketsync.Workspace, cid.Cid, error) {
	stale := fmt.Errorf("%w: conflict or branch head changed, refresh workspace status and review the conflict again", ErrBackupConflict)
	refs, err := s.sync.Status()
	if err != nil {
		return refs, cid.Undef, err
	}
	if expected == "" || expected != s.conflictVersion(refs) {
		return refs, cid.Undef, stale
	}
	refs, err = s.sync.Observe(ctx)
	if err != nil {
		return refs, cid.Undef, err
	}
	if expected != s.conflictVersion(refs) {
		return refs, cid.Undef, errors.Join(stale, s.recordTrackingHead(refs.Remote))
	}
	root, err := s.checkObservedRoot(refs, cid.Undef)
	return refs, root, err
}

type ConflictResolution string

const (
	ConflictManual     ConflictResolution = "manual"
	ConflictKeepLocal  ConflictResolution = "keep-local"
	ConflictKeepRemote ConflictResolution = "keep-remote"
)

func (s *PlanService) ResolveConflict(
	ctx context.Context,
	expected string,
	resolution ConflictResolution,
	message string,
) (*Result, error) {
	if resolution != ConflictManual && resolution != ConflictKeepLocal && resolution != ConflictKeepRemote {
		return nil, fmt.Errorf("unsupported backup conflict resolution %q", resolution)
	}
	if resolution != ConflictKeepRemote {
		if err := s.allowPublish(); err != nil {
			return nil, err
		}
	}
	if resolution != ConflictKeepLocal {
		if err := s.allowPull(); err != nil {
			return nil, err
		}
	}
	unlock, err := s.lockWorkspace()
	if err != nil {
		return nil, err
	}
	defer unlock()
	refs, root, err := s.selectedConflict(ctx, expected)
	if err != nil {
		return nil, err
	}
	stash := &refs.Stashes[0]
	checkout, err := s.history.Conflict()
	if err != nil {
		return nil, err
	}
	if checkout != nil && (checkout.StashID != stash.ID || checkout.LocalRoot != stash.CandidateRoot) {
		return nil, fmt.Errorf("conflict checkout does not match the selected stash")
	}
	if resolution != ConflictKeepRemote && !s.plan.Plain() {
		base, err := rootCID(stash.Base.Root)
		if err != nil {
			return nil, err
		}
		if _, _, err := s.mergeInputs(ctx, root, base); err != nil {
			return nil, err
		}
	}
	var mixed string
	if resolution == ConflictManual {
		if checkout == nil || checkout.RemoteRoot != root.String() || checkout.RemoteHead != refs.Remote {
			return nil, fmt.Errorf("%w: branch advanced beyond the selected merge inputs, preserve your conflict checkout and compare with the latest version", ErrBackupConflict)
		}
		mixed, err = s.installManualConflictCheckout(ctx, root, checkout)
		if err != nil {
			return nil, err
		}
	}
	var installed map[string]string
	var indexID string
	if resolution == ConflictKeepRemote {
		fingerprints, err := s.bindingFingerprints(ctx)
		if err != nil {
			return nil, err
		}
		installed, err = s.installBindings(ctx, root, fingerprints, &indexID, nil)
		if err != nil {
			return nil, err
		}
	}
	if resolution == ConflictKeepRemote {
		manifestFingerprint, err := s.manifestFingerprint()
		if err != nil {
			return nil, err
		}
		result := &Result{
			PlanID: s.plan.ID, PlanName: s.plan.Name, Branch: s.plan.Branch,
			Source: s.plan.ID, Profile: s.profile(), LocalRoot: root.String(), LocalCommit: refs.Remote.CommitID, IndexID: indexID,
			SourceFingerprint:   combinedFingerprint(installed),
			BindingFingerprints: installed, ManifestFingerprint: manifestFingerprint,
			CompletedAt: time.Now().UTC(),
		}
		return result, s.resolveStash(*stash, refs.Remote, result, "")
	}
	if err := s.resolveStash(*stash, refs.Remote, nil, mixed); err != nil {
		return nil, err
	}
	return s.backupLocked(ctx, message, ordinaryBackup)
}

func (s *PlanService) installManualConflictCheckout(ctx context.Context, root cid.Cid, checkout *ConflictCheckout) (indexID string, resultErr error) {
	conflictRoot := s.lockPath + ".conflicts"
	inside, err := pathWithin(conflictRoot, checkout.Path)
	if err != nil || !inside || filepath.Clean(checkout.Path) == filepath.Clean(conflictRoot) {
		return "", fmt.Errorf("unsafe backup conflict checkout path")
	}
	entries := make([]installTransactionEntry, 0, len(s.plan.Bindings))
	cleanupEntries := true
	defer func() {
		if cleanupEntries {
			resultErr = errors.Join(resultErr, cleanupInstallError(nil, entries))
		}
	}()
	for _, binding := range s.plan.Bindings {
		versions := filepath.Join(checkout.Path, safeID(binding.ID))
		localPath := filepath.Join(versions, "local")
		mergedPath := filepath.Join(versions, "merged")
		currentIsLocal, err := s.sameWorkingTree(ctx, binding.Source, localPath)
		if err != nil {
			return "", err
		}
		currentIsMerged, err := s.sameWorkingTree(ctx, binding.Source, mergedPath)
		if err != nil {
			return "", err
		}
		if currentIsMerged {
			continue
		}
		if !currentIsLocal {
			return "", fmt.Errorf(
				"binding %s changed after conflict checkout; preserve those edits and reconcile them into %s before retrying",
				binding.Name, mergedPath,
			)
		}
		entry, err := prepareInstallEntry(binding.Name, binding.Source, ".malt-sync-")
		if err != nil {
			return "", err
		}
		entry.Plain = s.plan.Plain()
		entry.HadCurrent = true
		entry.ExpectedFingerprint, err = s.liveFingerprint(ctx, binding.Source)
		if err != nil {
			return "", cleanupInstallError(err, []installTransactionEntry{entry})
		}
		entries = append(entries, entry)
		if matches, err := s.sameWorkingTree(ctx, binding.Source, localPath); err != nil || !matches {
			return "", errors.Join(err, fmt.Errorf("binding %s changed during manual resolution", binding.Name))
		}
		if err := copyPlaintextTree(ctx, mergedPath, entry.Next); err != nil {
			return "", fmt.Errorf("prepare resolved binding %s: %w", binding.Name, err)
		}
	}
	indexID, err = s.mergedIndex(ctx, entries, checkout)
	if err != nil || len(entries) == 0 {
		return indexID, err
	}
	cleanupEntries = false
	return indexID, s.installAccepted(ctx, root, s.syncTransactionPath(), entries)
}

func (s *PlanService) installBindings(ctx context.Context, root cid.Cid, expectedFingerprints map[string]string, indexID *string, completion *checkoutCompletion) (installed map[string]string, resultErr error) {
	journalPath := s.syncTransactionPath()
	if err := (installer{planID: s.plan.ID}).recoverInstallTransaction(journalPath); err != nil {
		return nil, err
	}
	entries := make([]installTransactionEntry, 0, len(s.plan.Bindings))
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			resultErr = errors.Join(resultErr, cleanupInstallError(nil, entries))
		}
	}()

	dataset, err := s.loadDataset(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("load filesystem for synchronization: %w", err)
	}
	if err := validateDatasetForPlan(dataset.manifest, s.plan); err != nil {
		return nil, err
	}
	installed = make(map[string]string, len(s.plan.Bindings))
	index := make(idx.Index)
	var previous idx.Index
	if (completion != nil && completion.preserveEdits) || dataset.plain != nil && *indexID != "" {
		previous, err = idx.Load(s.indexDir(), *indexID)
		if err != nil {
			return nil, err
		}
	}
	for _, binding := range s.plan.Bindings {
		entry, err := prepareInstallEntry(binding.Name, binding.Source, ".malt-sync-")
		if err != nil {
			return nil, err
		}
		entry.Plain = s.plan.Plain()
		entry.ExpectedFingerprint = expectedFingerprints[binding.ID]
		entries = append(entries, entry)
		parent, err := openInstallRoot(entry)
		if err != nil {
			return nil, err
		}
		if err := parent.root.Mkdir(parent.next, 0o700); err != nil {
			_ = parent.Close()
			return nil, err
		}
		nextRoot, err := parent.root.OpenRoot(parent.next)
		if err != nil {
			_ = parent.Close()
			return nil, err
		}
		_ = parent.Close()
		var restoreErr error
		if dataset.plain != nil && *indexID != "" {
			restoreErr = dataset.plain.restoreWorkspace(ctx, dataset, nextRoot, previous[binding.ID])
		} else {
			restoreErr = s.filesystem.RestoreBindingRoot(ctx, dataset, binding.ID, nextRoot, s.keyResolver())
		}
		// Hash the staged tree under its final display name. A local edit
		// after the rename must be detected on the next poll.
		if restoreErr == nil {
			installed[binding.ID], index[binding.ID], restoreErr = indexTree(ctx, nextRoot, filepath.Base(entry.Destination), s.plan.Plain())
		}
		closeErr := nextRoot.Close()
		if restoreErr != nil || closeErr != nil {
			if restoreErr == nil {
				restoreErr = closeErr
			}
			return nil, fmt.Errorf("prepare synchronized binding %s: %w", binding.Name, restoreErr)
		}
	}

	if completion != nil && completion.preserveEdits {
		if err := s.planMergedCheckout(ctx, previous, index, entries); err != nil {
			return nil, err
		}
	}
	for i := range entries {
		info, err := os.Lstat(entries[i].Destination)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return nil, fmt.Errorf("binding destination is not a safe directory: %s", entries[i].Destination)
			}
			entries[i].HadCurrent = true
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if entries[i].ExpectedFingerprint != "" {
			return nil, fmt.Errorf("binding destination disappeared during synchronization: %s", entries[i].Destination)
		}
	}

	*indexID, err = index.Save(s.indexDir())
	if err != nil {
		return nil, err
	}
	if completion != nil {
		if len(entries) == 0 {
			return nil, fmt.Errorf("checkout requires a bound workspace")
		}
		completion.IndexID, completion.Fingerprints = *indexID, installed
		entries[0].Completion = completion
	}
	cleanupStaging = false
	return installed, s.installAccepted(ctx, root, journalPath, entries)
}

// installAccepted takes ownership of staged entries. All downloads and
// decryption have finished before entering the trust promotion fence.
func (s *PlanService) installAccepted(ctx context.Context, root cid.Cid, journalPath string, entries []installTransactionEntry) error {
	for i := range entries {
		if journalPath != s.syncTransactionPath() || !entries[i].HadCurrent {
			continue
		}
		view, err := s.liveProjection(ctx, entries[i].Destination)
		if err != nil {
			return cleanupInstallError(err, entries)
		}
		entries[i].projectCheckout(view)
	}
	alias := PlanRootAlias(s.plan.BucketID, s.plan.Branch)
	started := false
	matched, err := s.roots.CompleteIfAccepted(alias, root, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		started = true
		return (installer{planID: s.plan.ID}).installPrepared(ctx, journalPath, entries)
	})
	if err == nil && !matched {
		err = fmt.Errorf("%w: accepted root for %s changed while preparing %s, retry the operation", ErrUnacceptedRoot, alias, root)
	}
	if !started {
		return cleanupInstallError(err, entries)
	}
	return err
}
