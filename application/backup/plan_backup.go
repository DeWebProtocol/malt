package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/dewebprotocol/malt-client/bucketsync"
	encryptedfs "github.com/dewebprotocol/malt-client/unixfs/encrypted"
	idx "github.com/dewebprotocol/malt-client/workspace"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
)

type backupMode uint8

const (
	ordinaryBackup backupMode = iota
	syncBackup
	localCommit
	scheduledCommit
)

func (mode backupMode) localOnly() bool { return mode == localCommit || mode == scheduledCommit }

// ScheduledCommit honors the offline policy while leaving publication to
// an explicit Push. A later timer tick cannot drain the pending commit.
func (s *PlanService) ScheduledCommit(ctx context.Context, message string) (*Result, error) {
	if err := s.allowPublish(); err != nil {
		return nil, err
	}
	return s.backup(ctx, message, scheduledCommit)
}

func (s *PlanService) Backup(ctx context.Context, message string) (*Result, error) {
	if err := s.allowPublish(); err != nil {
		return nil, err
	}
	return s.backup(ctx, message, ordinaryBackup)
}

func (s *PlanService) backup(ctx context.Context, message string, mode backupMode) (*Result, error) {
	unlock, err := s.lockWorkspace()
	if err != nil {
		return nil, fmt.Errorf("lock backup plan %s: %w", s.plan.Name, err)
	}
	defer unlock()
	return s.backupLocked(ctx, message, mode)
}

func (s *PlanService) backupLocked(ctx context.Context, message string, mode backupMode) (*Result, error) {
	result, err := s.prepareLocked(ctx, message, mode, nil)
	if mode == ordinaryBackup {
		s.trackPublication(result)
	}
	return result, err
}

func (s *PlanService) prepareLocked(ctx context.Context, message string, mode backupMode, untrack *untrackPath) (backupResult *Result, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.filesystem.RecoverSnapshots(ctx, s.snapshotDirectory()); err != nil {
		return nil, fmt.Errorf("recover local filesystem snapshots: %w", err)
	}
	if err := (installer{planID: s.plan.ID}).recoverInstallTransaction(s.syncTransactionPath()); err != nil {
		return nil, err
	}
	if pending, err := s.history.Pending(); err != nil {
		return nil, err
	} else if pending != nil {
		if recovered, err := s.recoverResolution(pending); err != nil {
			return nil, err
		} else if !recovered {
			if mode.localOnly() {
				return &pending.Result, fmt.Errorf("%w: push or resolve the existing local commit first", ErrPendingWorkspace)
			}
			return s.retryPending(ctx, *pending)
		}
	}
	last, err := s.lastBackup()
	if err != nil {
		return nil, err
	}
	manifestFingerprint, err := s.manifestFingerprint()
	if err != nil {
		return nil, err
	}
	if err := s.prepareCheckout(last, manifestFingerprint); err != nil {
		return nil, err
	}
	if last.CheckoutPending {
		if mode != syncBackup {
			return nil, fmt.Errorf("%w: finish checkout for %s before committing", ErrPendingWorkspace, s.plan.Name)
		}
		last.resumeCheckout()
		return last, nil
	}
	previous, err := idx.Load(s.indexDir(), last.IndexID)
	if err != nil {
		return nil, fmt.Errorf("read workspace index: %w", err)
	}
	baseline := previous
	if untrack != nil {
		baseline, err = untrack.excluding(previous)
		if err != nil {
			return nil, err
		}
	}
	projection, err := s.inspect(ctx, baseline)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeProjection(&projection, nil, ""); err != nil {
		return nil, err
	}
	if untrack != nil {
		if err := s.checkUntrack(*untrack, projection); err != nil {
			return nil, err
		}
	}
	before, index, err := s.scan(ctx, projection)
	if err != nil {
		return nil, err
	}
	if untrack != nil && len(baseline.Diff(index, s.plan.Plain())) > 0 {
		return nil, fmt.Errorf("commit other workspace changes before stopping tracking")
	}
	roots := map[string]string{}
	var pruned []string
	for _, b := range s.plan.Bindings {
		roots[b.ID] = b.Source
		if v := projection.views[b.ID]; v != nil {
			pruned = append(pruned, v.pruned...)
		}
	}
	idx.SetPruned(ctx, s.plan.ID, pruned)
	if last.IndexID != "" {
		if err := idx.RetainCurrent(s.indexDir(), last.IndexID); err != nil {
			return nil, fmt.Errorf("prune workspace indexes: %w", err)
		}
	}
	changed := make([]Binding, 0, len(s.plan.Bindings))
	for _, binding := range s.plan.Bindings {
		if last.IndexID != "" {
			if !previous[binding.ID].Equal(index[binding.ID], s.plan.Plain()) {
				changed = append(changed, binding)
			}
		} else if before[binding.ID] != last.BindingFingerprints[binding.ID] {
			changed = append(changed, binding)
		}
	}
	manifestChanged := manifestFingerprint != last.ManifestFingerprint
	if last.ForceSnapshot {
		changed = s.plan.Bindings
		manifestChanged = true
	}
	if len(changed) == 0 && !manifestChanged {
		workspace, err := s.sync.Status()
		if err != nil {
			return nil, err
		}
		if stash := firstBranchedStash(workspace); stash != nil {
			result := &Result{
				PlanID: s.plan.ID, PlanName: s.plan.Name, Branch: s.plan.Branch,
				Source: s.plan.ID, Profile: s.profile(),
				Base: stash.Base, CandidateRoot: stash.CandidateRoot,
			}
			return result, &ConflictError{Plan: s.plan.Name, Branch: stash.Branch}
		}
		now := time.Now().UTC()
		result := &Result{
			PlanID: s.plan.ID, PlanName: s.plan.Name, Branch: s.plan.Branch,
			Source: s.plan.ID, Profile: s.profile(),
			SourceFingerprint: combinedFingerprint(before), BindingFingerprints: before,
			ManifestFingerprint: manifestFingerprint, Skipped: true, CompletedAt: now, LocalRoot: last.LocalRoot,
		}
		// Two-way sync reports the combined result only after checking the
		// remote side, so a failed poll cannot reset its own retry counter.
		result.IndexID, result.LocalCommit = last.IndexID, last.LocalCommit
		if result.IndexID == "" {
			result.IndexID, err = index.Save(s.indexDir())
			if err != nil {
				return nil, err
			}
		}
		if last.CandidateRoot == last.LocalRoot {
			result.CandidateRoot = last.CandidateRoot
		}
		if mode == syncBackup {
			return result, nil
		}
		if err := s.history.RecordResult(s.plan.ID, *result); err != nil {
			return result, err
		}
		return result, nil
	}

	if err := idx.WaitStable(ctx, s.watch, roots, baseline, index); err != nil {
		return nil, err
	}
	workspace, err := s.sync.Status()
	if err != nil {
		return nil, err
	}
	if stash := firstBranchedStash(workspace); stash != nil {
		return nil, &ConflictError{Plan: s.plan.Name, Branch: stash.Branch}
	}
	if !workspace.Initialized {
		workspace, err = s.sync.Observe(ctx)
		if err != nil {
			return nil, err
		}
		if workspace.Remote.Root != "" || workspace.Base.Root != "" {
			return nil, fmt.Errorf("no matching local baseline for %s, restore the remote dataset to a separate directory and compare before publishing", s.plan.Name)
		}
		if err = s.sync.AdvanceBase(workspace.Base, workspace.Remote); err != nil {
			return nil, err
		}
		workspace.Base = workspace.Remote
	}
	if len(workspace.Stashes) != 0 {
		return nil, fmt.Errorf("%w in plan %s; resolve existing branch work first", ErrPendingWorkspace, s.plan.Name)
	}
	baseCID, err := rootCID(workspace.Base.Root)
	if err != nil {
		return nil, err
	}
	alias := PlanRootAlias(s.plan.BucketID, s.plan.Branch)
	accepted, acceptedErr := s.roots.AcceptedRoot(alias)
	acceptedBase := baseCID.Defined() && acceptedErr == nil && accepted.Equals(baseCID)
	// An observation or trust decision is not an installation. Never
	// claim an unrelated revision as the parent of work from this disk.
	if mode != ordinaryBackup || (s.plan.Scheduled() && s.Policy().WatchesFiles()) || s.plan.Layout != "" || last.LocalRoot != "" {
		if last.LocalRoot != workspace.Base.Root {
			return nil, fmt.Errorf("no matching local baseline for %s, restore the remote dataset to a separate directory and compare before publishing", s.plan.Name)
		}
	}
	if baseCID.Defined() && !acceptedBase {
		if accepted.Defined() && workspace.Remote.Root == accepted.String() && last.LocalRoot == workspace.Base.Root {
			return nil, fmt.Errorf("%w: local edits are based on %s, but %s was accepted before checkout; preserve edits and compare with a separate restore", ErrBackupConflict, baseCID, accepted)
		}
		recorded, checkErr := s.roots.HasCandidate(alias, baseCID, accepted)
		if checkErr != nil {
			return nil, checkErr
		}
		if !recorded && workspace.Remote.Root != workspace.Base.Root {
			return nil, fmt.Errorf("%w: edit base and remote Head differ, fetch and compare before publishing", ErrBackupConflict)
		}
		return nil, &UnacceptedRootError{Plan: s.plan.Name, Alias: alias, Observed: baseCID, Accepted: accepted, Cause: acceptedErr, CandidateRecorded: recorded}
	}
	needsUnchangedBindings := len(changed) != len(s.plan.Bindings)
	backend := maltcid.BackendKindUnknown
	if baseCID.Defined() {
		descriptor, _, parseErr := maltcid.ParseRoot(baseCID)
		if parseErr != nil || descriptor.Layout != maltcid.Map || descriptor.DerivationProfile != uint8(derivation.SHA256) {
			return nil, fmt.Errorf("backup plan base is not a supported Prefix Root with byte-label inputs")
		}
		profile, profileErr := maltcid.Profile(descriptor.Profile)
		if profileErr != nil {
			return nil, profileErr
		}
		backend = profile.Algorithm
	} else {
		backend, err = s.filesystem.DefaultBackend(ctx)
		if err != nil {
			return nil, fmt.Errorf("select filesystem commitment backend: %w", err)
		}
		if backend != maltcid.BackendKindKZG && backend != maltcid.BackendKindIPA {
			return nil, fmt.Errorf("filesystem commitment backend %q is unsupported", backend)
		}
	}
	base, err := s.sync.CurrentBase(baseCID)
	if err != nil {
		return nil, err
	}
	var baseDataset *PlanDataset
	// A durable local snapshot must not require the network to reuse a
	// manifest. Offline commits re-create all bound trees from pinned inputs.
	_, durable := s.filesystem.(frozenPublisher)
	if s.plan.Plain() && manifestChanged {
		changed = s.plan.Bindings
		needsUnchangedBindings = false
	}
	if durable && !s.plan.Plain() && (mode.localOnly() || s.Policy().Offline == "freeze" || manifestChanged || baseCID.Defined() && !needsUnchangedBindings) {
		changed = s.plan.Bindings
		needsUnchangedBindings = false
		manifestChanged = true
	}
	if !s.plan.Plain() && (needsUnchangedBindings || (!manifestChanged && acceptedBase)) {
		if !baseCID.Defined() {
			return nil, fmt.Errorf("encrypted filesystem base root is required to reuse unchanged data")
		}
		baseDataset, err = s.loadDataset(ctx, baseCID)
		if err != nil {
			return nil, fmt.Errorf("load encrypted filesystem base root %s: %w", baseCID, err)
		}
		if err := validateDatasetIdentity(baseDataset.manifest, s.plan); err != nil {
			return nil, err
		}
		if err := validateDatasetForPlan(baseDataset.manifest, s.plan); err != nil {
			return nil, err
		}
	}
	var epoch uint32
	var bucketKey, indexKey [32]byte
	if !s.plan.Plain() {
		epoch = s.keys.ActiveEpoch()
		bucketKey, err = s.keys.BucketKey(epoch, s.plan.BucketID)
		if err != nil {
			return nil, err
		}
		indexKey, err = s.keys.BucketKey(encryptedfs.NamespaceKeyEpoch, s.plan.BucketID)
		if err != nil {
			return nil, fmt.Errorf("load encrypted filesystem namespace key: %w", err)
		}
	}
	snapshot, err := s.filesystem.BeginSnapshot(ctx, backend, s.snapshotDirectory())
	if err != nil {
		return nil, fmt.Errorf("begin local filesystem snapshot: %w", err)
	}
	defer func() {
		if err := snapshot.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("clean local filesystem snapshot: %w", err))
		}
	}()
	preparedByID := make(map[string]encryptedfs.PreparedBinding, len(changed))
	var encryptedBytes int64
	for _, binding := range changed {
		if err := ValidateSource(binding.Source, s.protected); err != nil {
			return nil, fmt.Errorf("binding %s: %w", binding.Name, err)
		}
		sourceRoot, displayName, err := openPinnedSource(binding.Source)
		if err != nil {
			return nil, fmt.Errorf("pin binding %s: %w", binding.Name, err)
		}
		defer sourceRoot.Close()
		include := projection.views[binding.ID].filter()
		pinnedBefore, err := visitSelection(ctx, sourceRoot, displayName, include, nil)
		if err != nil {
			return nil, fmt.Errorf("fingerprint pinned binding %s: %w", binding.Name, err)
		}
		if pinnedBefore != before[binding.ID] {
			return nil, fmt.Errorf("binding %s changed before its MALT snapshot was pinned; retry", binding.Name)
		}
		prepared, err := snapshot.PrepareBinding(ctx, encryptedfs.BindingSource{
			Include:   include,
			DatasetID: s.plan.BucketID, DatasetName: s.plan.Name, Branch: s.plan.Branch,
			BindingID: binding.ID, BindingName: binding.Name, PathName: binding.PathName,
			Source: binding.Source, Root: sourceRoot,
			Epoch: epoch, BucketKey: bucketKey, IndexKey: indexKey,
		})
		if err != nil {
			return nil, fmt.Errorf("build local MALT binding %s: %w", binding.Name, err)
		}
		if prepared.SourceFingerprint != pinnedBefore {
			if !s.plan.Plain() {
				return nil, fmt.Errorf("binding %s changed while its bytes were encrypted; retry", binding.Name)
			}
			return nil, fmt.Errorf("binding %s changed during staging; retry", binding.Name)
		}
		after, err := visitSelection(ctx, sourceRoot, displayName, include, nil)
		if err != nil {
			return nil, err
		}
		if after != before[binding.ID] {
			return nil, fmt.Errorf("binding %s changed while its MALT snapshot was being created; retry", binding.Name)
		}
		preparedByID[binding.ID] = prepared
		encryptedBytes += prepared.EncryptedBytes
	}
	prepared := make([]encryptedfs.PreparedBinding, 0, len(s.plan.Bindings))
	for _, binding := range s.plan.Bindings {
		if value, ok := preparedByID[binding.ID]; ok {
			prepared = append(prepared, value)
			continue
		}
		baseBinding, ok := baseDataset.Binding(binding.ID)
		if !ok {
			return nil, fmt.Errorf("encrypted filesystem base root has no unchanged binding %q", binding.Name)
		}
		prepared = append(prepared, encryptedfs.PreparedBinding{
			Manifest: encryptedfs.BindingManifest{
				ID: binding.ID, Name: binding.Name, PathName: binding.PathName,
				Token: baseBinding.Manifest.Token,
			},
			Root: baseBinding.Root,
		})
	}
	request := PlanDatasetBuildRequest{
		Request: encryptedfs.DatasetBuildRequest{
			DatasetID: s.plan.BucketID, PlanID: s.plan.ID, DatasetName: s.plan.Name,
			Branch: s.plan.Branch, Epoch: epoch, BucketKey: bucketKey, IndexKey: indexKey,
			Bindings: prepared,
		},
	}
	if !manifestChanged && baseDataset != nil {
		request.ReuseManifest = baseDataset
	}
	built, err := snapshot.BuildDataset(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("build MALT dataset: %w", err)
	}
	candidate := built.Root
	encryptedBytes += built.EncryptedBytes
	if !candidate.Defined() {
		return nil, fmt.Errorf("backup plan produced no candidate root")
	}
	if err := s.recheckSelection(ctx, baseline, projection); err != nil {
		return nil, err
	}
	unchanged := s.plan.Plain() && candidate.Equals(baseCID)
	message = strings.TrimSpace(message)
	if message == "" {
		message = strings.TrimSpace(s.plan.Message)
	}
	if message == "" {
		message = "encrypted MALT-native backup"
		if s.plan.Plain() {
			message = "UnixFS workspace update"
		}
	}
	// Build the detached signature before freezing any publication state.
	// An offline coalescing workspace keeps its old index and remains dirty.
	var signed bucketsync.Stash
	var offline error
	if durable && !unchanged {
		signed, offline = s.prepareCommit(ctx, candidate, base, message, mode)
		if signed.SignedCommit == nil {
			if offline == nil {
				offline = fmt.Errorf("signer returned no local commit")
			}
			return nil, offline
		}
	}
	indexID, err := index.Save(s.indexDir())
	if err != nil {
		return nil, fmt.Errorf("save workspace index: %w", err)
	}
	if unchanged {
		result := &Result{PlanID: s.plan.ID, PlanName: s.plan.Name, Branch: s.plan.Branch, Source: s.plan.ID, Profile: s.profile(), Base: base, LocalRoot: base.Root, LocalCommit: base.CommitID, Skipped: true, CompletedAt: time.Now().UTC(), IndexID: indexID, BindingFingerprints: before, SourceFingerprint: combinedFingerprint(before), ManifestFingerprint: manifestFingerprint}
		return result, s.history.RecordResult(s.plan.ID, *result)
	}
	if durable {
		if err := s.freeze(ctx, snapshot); err != nil {
			return nil, err
		}
	} else {
		if mode.localOnly() {
			return nil, fmt.Errorf("filesystem cannot retain local commits")
		}
		if err := snapshot.Publish(ctx); err != nil {
			return nil, fmt.Errorf("publish locally verified snapshot: %w", err)
		}
	}
	candidateBase := cid.Undef
	if acceptedErr == nil && accepted.Defined() {
		candidateBase = accepted
	}
	result := &Result{
		PlanID: s.plan.ID, PlanName: s.plan.Name, Branch: s.plan.Branch,
		Source: s.plan.ID, Profile: s.profile(), KeyEpoch: epoch,
		IndexID: indexID, Pending: true, EncryptedBytes: encryptedBytes, SourceFingerprint: combinedFingerprint(before),
		BindingFingerprints: cloneFingerprints(before), ChangedBindings: bindingNames(changed),
		ManifestFingerprint: manifestFingerprint, Base: base, CandidateRoot: candidate.String(), LocalRoot: candidate.String(),
	}
	candidateBaseText := ""
	if candidateBase.Defined() {
		candidateBaseText = candidateBase.String()
	}
	pending := PendingBackup{Frozen: durable,
		BucketID: s.plan.BucketID, PlanID: s.plan.ID, Message: message,
		CandidateBase: candidateBaseText, CandidateRecorded: true,
		Result: *result, CreatedAt: time.Now().UTC(),
	}
	if durable {
		// One history mutation commits the index, signed intent and replay ID.
		// A restart can rebuild the workspace stash from this record alone.
		pending.StashID, pending.PushID = signed.ID, signed.PushID
		pending.SignedCommit, pending.CreatedAt = signed.SignedCommit, signed.CreatedAt
		pending.Result.LocalCommit = signed.SignedCommit.ID
		registry, ok := s.roots.(publicationPolicy)
		if !ok {
			return nil, fmt.Errorf("workspace lacks a durable publication policy")
		}
		err = registry.RecordPublication(alias, s.publicationSource(), pending.publication())
	} else {
		err = s.roots.ObserveCandidate(alias, candidate, candidateBase, s.publicationSource())
	}
	if err != nil {
		return nil, fmt.Errorf("record locally verified workspace candidate %s: %w", candidate, err)
	}
	if err := s.history.SetPending(pending); err != nil {
		return nil, fmt.Errorf("journal backup plan candidate %s: %w", candidate, err)
	}
	result, err = s.publishCommit(ctx, pending, false, mode.localOnly() || offline != nil)
	if offline != nil {
		err = errors.Join(err, fmt.Errorf("local commit %s saved: %w", pending.Result.LocalCommit, offline))
	}
	return result, err
}

func (s *PlanService) retryPending(ctx context.Context, pending PendingBackup) (*Result, error) {
	if pending.Result.Profile != s.profile() {
		result := pending.Result
		return &result, fmt.Errorf(
			"%w; pending backup uses unsupported profile %q",
			ErrPendingWorkspace, pending.Result.Profile,
		)
	}
	if pending.BucketID != s.plan.BucketID || pending.PlanID != s.plan.ID || pending.Result.PlanID != s.plan.ID {
		return nil, fmt.Errorf("%w; pending work belongs to another backup plan", ErrPendingWorkspace)
	}
	candidate, err := cid.Parse(pending.Result.CandidateRoot)
	if err != nil {
		return nil, err
	}
	if !pending.CandidateRecorded {
		result := pending.Result
		return &result, fmt.Errorf("%w; encrypted filesystem pending backup has no durable local-candidate record", ErrPendingWorkspace)
	}
	candidateBase, err := rootCID(pending.CandidateBase)
	if err != nil {
		return nil, fmt.Errorf("decode pending backup candidate base: %w", err)
	}
	alias := PlanRootAlias(s.plan.BucketID, s.plan.Branch)
	_, durable := s.filesystem.(frozenPublisher)
	if pending.Frozen != durable {
		return nil, fmt.Errorf("%w: pending publication does not match workspace storage", ErrPendingWorkspace)
	}
	var verified bool
	if pending.Frozen {
		registry, ok := s.roots.(publicationPolicy)
		if !ok {
			return nil, fmt.Errorf("workspace lacks a durable publication policy")
		}
		verified, err = registry.HasPublication(alias, s.publicationSource(), pending.publication())
	} else if accepted, e := s.roots.AcceptedRoot(alias); e == nil && accepted.Equals(candidate) {
		verified = true
	} else {
		verified, err = s.roots.HasCandidate(alias, candidate, candidateBase)
	}
	if err != nil {
		return nil, fmt.Errorf("validate locally verified pending candidate %s: %w", candidate, err)
	}
	if !verified {
		return nil, fmt.Errorf("%w; durable trust state has no exact pending candidate %s", ErrPendingWorkspace, candidate)
	}
	return s.publishCommit(ctx, pending, true, false)
}

func (s *PlanService) publishCommit(ctx context.Context, pending PendingBackup, retry, localOnly bool) (*Result, error) {
	result := pending.Result
	if err := pending.checkFrozenCommit(); err != nil {
		return &result, err
	}
	candidate, err := cid.Parse(result.CandidateRoot)
	if err != nil {
		return nil, err
	}
	result.RetriedPending = retry
	workspace, err := s.sync.Status()
	if err != nil {
		return &result, err
	}
	stash, found, err := pendingStash(workspace, pending, candidate.String())
	if err != nil {
		return &result, err
	}
	if !workspace.Initialized {
		return &result, fmt.Errorf("%w; plan workspace is not initialized", ErrPendingWorkspace)
	}
	if pending.Resolution != nil && !found {
		return &result, fmt.Errorf("%w: run sync to finish the recorded conflict resolution", ErrPendingWorkspace)
	}
	if pending.StashID != "" && !found {
		stash, err = s.sync.RestorePending(bucketsync.Stash{
			SignedCommit: pending.SignedCommit, ID: pending.StashID, PushID: pending.PushID, CandidateRoot: candidate.String(),
			Base: result.Base, Message: pending.Message, RequestFrozen: true,
			Status: "pending", CreatedAt: pending.CreatedAt,
		})
		if err != nil {
			return &result, err
		}
		found = true
	}
	if found && stash.Status == "branched" {
		result.ReconciledPending = true
		if result.Push.Result.Status != "branched" {
			result.Push.Workspace = workspace
		}
		return &result, &ConflictError{Plan: s.plan.Name, Branch: stash.Branch, Push: result.Push}
	}
	if !found {
		stash, err = s.sync.Stage(candidate, result.Base, cid.Undef, pending.Message)
		if err != nil {
			return &result, err
		}
	}
	if pending.Frozen {
		if stash.SignedCommit == nil || stash.SignedCommit.ID != pending.SignedCommit.ID {
			return &result, fmt.Errorf("local commit differs from pending signed request")
		}
		if retry {
			signer, ok := s.sync.(stashSigner)
			if !ok {
				return &result, fmt.Errorf("workspace lacks a local commit signer")
			}
			if _, err := signer.SignStash(ctx, stash, false); err != nil {
				return &result, err
			}
		}
	} else if err := s.history.MarkPendingStaged(candidate.String(), stash); err != nil {
		return &result, err
	}
	if localOnly {
		return &result, nil
	}
	if err := s.requireCurrentRules(ctx, &pending); err != nil {
		return &result, err
	}
	if pending.Frozen {
		publisher, ok := s.filesystem.(frozenPublisher)
		if !ok {
			return &result, fmt.Errorf("cannot publish frozen workspace")
		}
		if err := publisher.PublishFrozen(ctx, s.commitDirectory(), candidate); err != nil {
			return &result, fmt.Errorf("local commit %s saved; publish snapshot: %w", result.LocalCommit, err)
		}
	}
	push, err := s.sync.Push(ctx, candidate, cid.Undef, pending.Message)
	if err != nil {
		return &result, err
	}
	result.Push = push
	result.Pending = false
	// A one-way backup keeps the acknowledged commit as its base, even
	// when a subsequent observation finds a newer commit. A server merge
	// from a previously frozen request always needs reconciliation.
	result.CheckoutPending = s.plan.Plain() && needsCheckout(push) && (s.Policy().Pull != "never" || push.Result.Status == "merged")
	result.CompletedAt = time.Now().UTC()
	if push.Result.Status == "branched" {
		if err := s.history.MarkPendingConflict(candidate.String(), result); err != nil {
			return &result, err
		}
		return &result, &ConflictError{Plan: s.plan.Name, Push: push}
	}
	if err := s.history.CompletePending(candidate.String(), s.plan.ID, result); err != nil {
		return &result, err
	}
	return &result, s.finishPublication(pending)
}

func (s *PlanService) bindingFingerprints(ctx context.Context) (map[string]string, error) {
	result := make(map[string]string, len(s.plan.Bindings))
	for _, binding := range s.plan.Bindings {
		if err := ValidateSource(binding.Source, s.protected); err != nil {
			return nil, fmt.Errorf("binding %s: %w", binding.Name, err)
		}
		fingerprint, err := s.liveFingerprint(ctx, binding.Source)
		if err != nil {
			return nil, fmt.Errorf("fingerprint binding %s: %w", binding.Name, err)
		}
		result[binding.ID] = fingerprint
	}
	return result, nil
}

func (s *PlanService) lastBackup() (*Result, error) {
	states, err := s.history.Snapshot()
	if err != nil {
		return nil, err
	}
	last := states[s.plan.ID].LastResult
	if last == nil {
		return &Result{}, nil
	}
	if last.Profile != s.profile() {
		return nil, fmt.Errorf("backup history uses unsupported profile %q", last.Profile)
	}
	return last, nil
}

func rootCID(raw string) (cid.Cid, error) {
	if strings.TrimSpace(raw) == "" {
		return cid.Undef, nil
	}
	value, err := cid.Parse(raw)
	if err != nil {
		return cid.Undef, fmt.Errorf("decode backup base root: %w", err)
	}
	return value, nil
}

func bindingNames(values []Binding) []string {
	result := make([]string, len(values))
	for i := range values {
		result[i] = values[i].Name
	}
	sort.Strings(result)
	return result
}

func combinedFingerprint(values map[string]string) string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	hash := sha256.New()
	for _, key := range keys {
		_, _ = hash.Write([]byte(key))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(values[key]))
		_, _ = hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func cloneFingerprints(values map[string]string) map[string]string {
	result := make(map[string]string, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}

func safeID(value string) string {
	return strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(value)
}
