package gateway_test

import (
	"errors"
	"testing"

	"github.com/dewebprotocol/malt-client/application/backup"
	cid "github.com/ipfs/go-cid"
)

func conflictVersion(t *testing.T, d *device) string {
	t.Helper()
	status, err := d.svc.ConflictStatus()
	requireOK(t, err)
	if status.ConflictVersion == "" {
		t.Fatalf("no conflict version: %+v", status)
	}
	return status.ConflictVersion
}

func TestWorkspaceRejectsConfirmationForReplacedConflict(t *testing.T) {
	ctx := t.Context()
	d, peer, _ := conflictingDevices(t, false)
	old, err := d.svc.WorkspaceStatus(ctx)
	requireOK(t, err)
	if old.ConflictVersion != conflictVersion(t, d) {
		t.Fatal("status and conflict list disagree")
	}
	// Another app resolves the reviewed conflict and encounters a new one.
	_, err = d.svc.ResolveConflict(ctx, old.ConflictVersion, backup.ConflictKeepRemote, "")
	requireOK(t, err)
	d.write(t, "value.txt", "mine again")
	peer.write(t, "value.txt", "peer again")
	peerResult, err := peer.svc.Backup(ctx, "peer again")
	requireOK(t, err)
	_, err = d.svc.Sync(ctx, "second conflict")
	if !errors.Is(err, backup.ErrUnacceptedRoot) {
		t.Fatalf("expected pending remote approval: %v", err)
	}
	_, err = d.roots.AcceptObserved(d.alias(), cid.MustParse(peerResult.LocalRoot), "unixfs", "", "test")
	requireOK(t, err)
	_, err = d.svc.Sync(ctx, "revisit conflict")
	var conflict *backup.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected preserved conflict: %v", err)
	}
	current := conflictVersion(t, d)
	if old.ConflictVersion == current || conflict.ConflictVersion != current {
		t.Fatal("sync did not identify the new conflict")
	}
	d.write(t, "late.txt", "unrelated edit")
	d.open(t)
	for _, choice := range []backup.ConflictResolution{backup.ConflictKeepLocal, backup.ConflictKeepRemote, backup.ConflictManual} {
		if _, err := d.svc.ResolveConflict(ctx, old.ConflictVersion, choice, "stale"); !errors.Is(err, backup.ErrBackupConflict) {
			t.Fatalf("%s accepted stale confirmation: %v", choice, err)
		}
	}
	if _, err := d.svc.Merge(ctx, old.ConflictVersion, "stale"); !errors.Is(err, backup.ErrBackupConflict) {
		t.Fatalf("merge accepted stale confirmation: %v", err)
	}
	if _, err := d.svc.SyncWithOptions(ctx, "stale", backup.SyncOptions{ExpectedConflict: old.ConflictVersion}); !errors.Is(err, backup.ErrBackupConflict) {
		t.Fatalf("confirmed retry accepted stale conflict: %v", err)
	}
	expectFile(t, d.plan.Bindings[0].Source, "late.txt", "unrelated edit")
	expectFile(t, d.plan.Bindings[0].Source, "value.txt", "mine again")
	after, err := d.svc.Fetch(ctx)
	requireOK(t, err)
	if after.CommitID != peerResult.LocalCommit || conflictVersion(t, d) != current {
		t.Fatal("stale decision modified the branch or consumed the new conflict")
	}
}

func TestWorkspaceRefreshesHeadBeforeAcceptingConflictChoice(t *testing.T) {
	ctx := t.Context()
	d, peer, _ := conflictingDevices(t, false)
	version := conflictVersion(t, d)
	peer.write(t, "value.txt", "newer")
	next, err := peer.svc.Backup(ctx, "advance")
	requireOK(t, err)
	// No explicit fetch. The resolution must observe the change itself.
	if _, err := d.svc.ResolveConflict(ctx, version, backup.ConflictKeepRemote, "stale"); !errors.Is(err, backup.ErrBackupConflict) {
		t.Fatalf("unexpected resolution result: %v", err)
	}
	if conflictVersion(t, d) == version {
		t.Fatal("the new tip did not invalidate the old decision")
	}
	_, err = d.roots.AcceptObserved(d.alias(), cid.MustParse(next.LocalRoot), "unixfs", "", "test")
	requireOK(t, err)
	if _, err := d.svc.Merge(ctx, version, "stale"); !errors.Is(err, backup.ErrBackupConflict) {
		t.Fatalf("accepting the new root revived an old confirmation: %v", err)
	}
	expectFile(t, d.plan.Bindings[0].Source, "value.txt", "mine")
	_, err = d.svc.ResolveConflict(ctx, conflictVersion(t, d), backup.ConflictKeepRemote, "reviewed")
	requireOK(t, err)
	expectFile(t, d.plan.Bindings[0].Source, "value.txt", "newer")
	d.write(t, "late.txt", "do not publish")
	if _, err := d.svc.SyncWithOptions(ctx, "obsolete", backup.SyncOptions{ExpectedConflict: version}); !errors.Is(err, backup.ErrBackupConflict) {
		t.Fatalf("retry after resolution: %v", err)
	}
	after, err := d.svc.Fetch(ctx)
	requireOK(t, err)
	if after.CommitID != next.LocalCommit {
		t.Fatal("confirmed retry published new edits after the conflict was resolved")
	}
}
