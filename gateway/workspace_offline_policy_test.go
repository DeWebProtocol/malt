package gateway_test

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/policy"
	cid "github.com/ipfs/go-cid"
)

func TestWorkspaceCoalescesDisconnectedEdits(t *testing.T) {
	for _, layout := range []string{"flat-v1", "rooted-v1"} {
		t.Run(layout, func(t *testing.T) {
			ctx := t.Context()
			d := initialDevice(t, layout, "")
			before, err := d.svc.WorkspaceStatus(ctx)
			requireOK(t, err)
			d.link.offline.Store(true)
			for _, edit := range []string{"draft", "revised"} {
				d.write(t, "value.txt", edit)
				if _, err := d.svc.SyncWithOptions(ctx, "sync", backup.SyncOptions{Watch: true}); err == nil {
					t.Fatal("disconnected sync succeeded")
				}
				d.open(t)
				status, err := d.svc.WorkspaceStatus(ctx)
				requireOK(t, err)
				if status.Pending || status.LocalCommit != before.LocalCommit || status.Base != before.Base || len(status.Changes) != 1 {
					t.Fatalf("disconnected sync advanced the index: %+v", status)
				}
			}
			d.write(t, "value.txt", "latest")
			d.link.offline.Store(false)
			r, err := d.svc.Backup(ctx, "online")
			requireOK(t, err)
			if r.Pending || r.RetriedPending || r.Push.Result.Head.Revision != before.Base.Revision+1 || r.Push.Result.Candidate.MergePolicy != "" {
				t.Fatalf("unexpected publication after reconnect: %+v", r)
			}
			archived, err := d.svc.ArchiveTo(ctx, t.TempDir(), cid.MustParse(r.LocalRoot))
			requireOK(t, err)
			expectFile(t, filepath.Join(archived, "docs"), "value.txt", "latest")
		})
	}
}

func TestWorkspaceFailedFirstOfflineCommitIsNotRetried(t *testing.T) {
	ctx := t.Context()
	d := initialDevice(t, "flat-v1", "").clone(t)
	d.write(t, "value.txt", "draft")
	d.link.offline.Store(true)
	if _, err := d.svc.Commit(ctx, "disconnected"); err == nil {
		t.Fatal("fresh device signed without a known author")
	}
	d.open(t)
	state, err := d.svc.WorkspaceStatus(ctx)
	requireOK(t, err)
	if state.Pending || len(state.Changes) != 1 {
		t.Fatalf("failed signature advanced the workspace: %+v", state)
	}
	d.write(t, "value.txt", "corrected")
	d.link.offline.Store(false)
	_, err = d.svc.Backup(ctx, "fresh")
	requireOK(t, err)
	expectFile(t, d.clone(t).plan.Bindings[0].Source, "value.txt", "corrected")
}

func TestWorkspaceScheduledCommitWaitsForManualPush(t *testing.T) {
	ctx := t.Context()
	d := initialDevice(t, "flat-v1", "")
	d.plan.Overrides = policy.Options{Push: "manual", Pull: "manual"}
	d.open(t)
	d.write(t, "value.txt", "draft")
	d.link.offline.Store(true)
	if _, err := d.svc.ScheduledCommit(ctx, "offline"); err == nil {
		t.Fatal("automatic commit ignored offline coalescing")
	}
	d.link.offline.Store(false)
	d.write(t, "value.txt", "published later")
	r, err := d.svc.ScheduledCommit(ctx, "online")
	requireOK(t, err)
	if !r.Pending || r.LocalCommit == "" {
		t.Fatal("timer published a manual-push commit")
	}
	d.open(t)
	d.write(t, "value.txt", "another draft")
	if _, err := d.svc.ScheduledCommit(ctx, "next timer"); !errors.Is(err, backup.ErrPendingWorkspace) {
		t.Fatalf("timer did not preserve the outstanding commit: %v", err)
	}
	pushed, err := d.svc.Push(ctx)
	requireOK(t, err)
	if pushed.Push.Result.Commit.ID != r.LocalCommit {
		t.Fatal("published a different commit")
	}
}

type loseFirstPushReceipt struct {
	http.RoundTripper
	lost bool
}

func (l *loseFirstPushReceipt) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := l.RoundTripper.RoundTrip(r)
	if err == nil && strings.HasSuffix(r.URL.Path, "/push") && resp.StatusCode == http.StatusCreated && !l.lost {
		l.lost = true
		_ = resp.Body.Close()
		return nil, errors.New("lost publication receipt")
	}
	return resp, err
}

func TestWorkspacePreservesFrozenPublicationAcrossProfileChange(t *testing.T) {
	for _, failure := range []string{"offline-freeze", "lost-receipt"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			d := initialDevice(t, "flat-v1", "")
			d.plan.Profile = policy.Backup
			loss := &loseFirstPushReceipt{RoundTripper: d.link.RoundTripper}
			if failure == "offline-freeze" {
				d.plan.Overrides = policy.Options{Offline: "freeze"}
				d.link.offline.Store(true)
			} else {
				d.link.RoundTripper = loss
			}
			d.open(t)
			d.write(t, "value.txt", "committed")
			r, err := d.svc.Backup(ctx, "frozen")
			if err == nil || r == nil || !r.Pending || r.LocalCommit == "" || failure == "lost-receipt" && !loss.lost {
				t.Fatalf("publication not retained: %+v err=%v", r, err)
			}
			d.write(t, "value.txt", "later")
			d.plan.Profile, d.plan.Overrides = policy.SyncDrive, policy.Options{}
			d.link.offline.Store(false)
			d.open(t)
			pushed, err := d.svc.Push(ctx)
			requireOK(t, err)
			receipt := pushed.Push.Result
			if receipt.Head.Revision != r.Base.Revision+1 || receipt.Candidate.ID != r.LocalCommit || receipt.Candidate.MergePolicy != "preserve" {
				t.Fatalf("retry changed the original request: %+v", receipt)
			}
			archived, err := d.svc.ArchiveTo(ctx, t.TempDir(), cid.MustParse(r.LocalRoot))
			requireOK(t, err)
			expectFile(t, filepath.Join(archived, "docs"), "value.txt", "committed")
			expectFile(t, d.plan.Bindings[0].Source, "value.txt", "later")
		})
	}
}

func TestWorkspaceFirstCommitSurvivesAcceptingAnotherDevice(t *testing.T) {
	ctx := t.Context()
	d := emptyDevice(t, "flat-v1", "")
	d.plan.Profile = policy.GitLike
	d.open(t)
	p := d.plan
	p.Bindings = append([]backup.Binding(nil), p.Bindings...)
	p.Bindings[0].Source = t.TempDir()
	peer := &device{plan: p, dir: t.TempDir(), link: d.link}
	peer.open(t)
	d.write(t, "value.txt", "my edit")
	local, err := d.svc.Commit(ctx, "local")
	requireOK(t, err)
	peer.write(t, "value.txt", "first push")
	published, err := peer.svc.Backup(ctx, "other")
	requireOK(t, err)
	head, err := d.svc.Fetch(ctx)
	requireOK(t, err)
	_, err = d.roots.AcceptObserved(d.alias(), cid.MustParse(head.Root), "unixfs", "", "explicit")
	requireOK(t, err)
	d.open(t)
	result, err := d.svc.Push(ctx)
	if !errors.Is(err, backup.ErrBackupConflict) || result == nil || result.Push.Result.Status != "branched" || result.Push.Result.Candidate.ID != local.LocalCommit {
		t.Fatalf("lost signed sibling: %+v, %v", result, err)
	}
	status, err := d.svc.WorkspaceStatus(ctx)
	requireOK(t, err)
	if status.Accepted != published.LocalRoot || len(status.Conflicts) != 1 || status.Remote.Root != published.LocalRoot {
		t.Fatalf("unexpected main or trust change: %+v", status)
	}
}

func TestWorkspaceMergePreservesLocallyAddedBinding(t *testing.T) {
	ctx := t.Context()
	d := initialDevice(t, "flat-v1", "e2ee")
	peer := d.clone(t)
	extra := backup.Binding{ID: "extra", Name: "extra", PathName: "extra", Source: t.TempDir(), CreatedAt: d.plan.CreatedAt}
	d.plan.Bindings = append(d.plan.Bindings, extra)
	d.open(t)
	requireOK(t, os.WriteFile(filepath.Join(extra.Source, "local.txt"), []byte("new directory"), 0600))
	peer.write(t, "value.txt", "edited remotely")
	r, err := peer.svc.Backup(ctx, "remote")
	requireOK(t, err)
	if _, err = d.svc.Backup(ctx, "new binding"); !errors.Is(err, backup.ErrBackupConflict) {
		t.Fatalf("expected conflict: %v", err)
	}
	_, err = d.svc.Fetch(ctx)
	requireOK(t, err)
	_, err = d.roots.AcceptObserved(d.alias(), cid.MustParse(r.LocalRoot), "unixfs", "", "test")
	requireOK(t, err)
	merged, err := d.svc.Merge(ctx, conflictVersion(t, d), "combine")
	if !errors.Is(err, backup.ErrUnacceptedRoot) || merged == nil || merged.Push.Result.Status != "fast_forward" {
		t.Fatalf("merge failed: %v, %+v", err, merged)
	}
	restored := d.clone(t)
	if len(restored.plan.Bindings) != 2 {
		t.Fatalf("lost binding: %+v", restored.plan.Bindings)
	}
	for _, b := range restored.plan.Bindings {
		if b.ID == extra.ID {
			expectFile(t, b.Source, "local.txt", "new directory")
		} else {
			expectFile(t, b.Source, "value.txt", "edited remotely")
		}
	}
}
