package gateway_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/workspace"
	cid "github.com/ipfs/go-cid"
)

func approveRules(t *testing.T, d *device) backup.IgnorePreview {
	t.Helper()
	p, err := d.svc.IgnorePreview(t.Context())
	requireOK(t, err)
	if p.Digest == "" || len(p.Changes) == 0 {
		t.Fatalf("expected policy review: %+v", p)
	}
	requireOK(t, d.svc.IgnoreApprove(t.Context(), p.Digest))
	return p
}

func TestWorkspaceRulesProjectBothSnapshotFormats(t *testing.T) {
	for _, mode := range []struct{ layout, enc string }{{"flat-v1", ""}, {"rooted-v1", ""}, {"flat-v1", "e2ee"}} {
		t.Run(mode.layout+mode.enc, func(t *testing.T) {
			ctx := t.Context()
			d := initialDevice(t, mode.layout, mode.enc)
			cfg := workspace.DefaultIgnoreConfig("")
			d.ignore = &cfg
			d.open(t)
			d.write(t, ".gitignore", "*.log\nnode_modules/\n")
			d.write(t, ".stignore", "!included.csv\n*.csv\n")
			d.write(t, ".maltignore", "!public.log\n")
			for _, name := range []string{"private.log", "public.log", "included.csv", "other.csv", "~$port.docx", "Report.docx"} {
				d.write(t, name, "test")
			}
			source := d.plan.Bindings[0].Source
			requireOK(t, os.Mkdir(filepath.Join(source, "node_modules"), 0700))
			d.write(t, "node_modules/module.js", "local")
			approveRules(t, d)
			r, err := d.svc.Backup(ctx, "only managed files")
			requireOK(t, err)
			archived, err := d.svc.ArchiveTo(ctx, t.TempDir(), cid.MustParse(r.LocalRoot))
			requireOK(t, err)
			base := filepath.Join(archived, "docs")
			for _, name := range []string{"private.log", "other.csv", "~$port.docx", "node_modules", ".stignore"} {
				if _, err := os.Stat(filepath.Join(base, name)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected managed path %q: %v", name, err)
				}
			}
			for _, name := range []string{"public.log", "included.csv", "Report.docx"} {
				expectFile(t, base, name, "test")
			}
			expectFile(t, base, ".maltignore", "!public.log\n")
			expectFile(t, base, ".gitignore", "*.log\nnode_modules/\n")
			d.write(t, "private.log", "not a change")
			requireOK(t, os.Remove(filepath.Join(source, "~$port.docx")))
			d.open(t)
			state, err := d.svc.WorkspaceStatus(ctx)
			requireOK(t, err)
			if len(state.Changes) > 0 {
				t.Fatalf("ignored files dirtied workspace: %+v", state)
			}
		})
	}
}

func TestWorkspaceRulesPreserveTrackedFilesUntilExplicitUntrack(t *testing.T) {
	ctx := t.Context()
	d := initialDevice(t, "flat-v1", "")
	cfg := workspace.DefaultIgnoreConfig("")
	d.ignore = &cfg
	d.open(t)
	_, err := d.svc.Backup(ctx, "seed rules")
	requireOK(t, err)
	if _, err := d.svc.IgnoreUntrack(ctx, "", "value.txt"); err == nil {
		t.Fatal("allowed removal without any ignore rule")
	}
	requireOK(t, d.svc.IgnoreAdd(ctx, "*.txt"))
	if _, err := d.svc.Backup(ctx, ""); !errors.Is(err, backup.ErrIgnoreReview) {
		t.Fatalf("unreviewed rule change: %v", err)
	}
	approveRules(t, d)
	check, err := d.svc.IgnoreCheck(ctx, "", "value.txt")
	requireOK(t, err)
	if !check.Tracked || check.Ignored || !check.Match.Ignored {
		t.Fatalf("lost tracked file: %+v", check)
	}
	d.write(t, "value.txt", "still tracked")
	d.write(t, "untracked.txt", "private")
	r, err := d.svc.Backup(ctx, "edit tracked")
	requireOK(t, err)
	_, err = d.roots.AcceptCandidate(d.alias(), cid.MustParse(r.LocalRoot), "test")
	requireOK(t, err)
	previous := d.clone(t)
	expectFile(t, previous.plan.Bindings[0].Source, "value.txt", "still tracked")
	requireLocalOnly(t, previous, "untracked.txt")
	d.write(t, "other.js", "unrelated")
	if _, err := d.svc.IgnoreUntrack(ctx, "", "value.txt"); err == nil {
		t.Fatal("included unrelated work in an untrack commit")
	}
	requireOK(t, os.Remove(filepath.Join(d.plan.Bindings[0].Source, "other.js")))
	untracked, err := d.svc.IgnoreUntrack(ctx, "", "value.txt")
	requireOK(t, err)
	if !untracked.Pending || untracked.LocalCommit == "" {
		t.Fatalf("no signed removal: %+v", untracked)
	}
	d.open(t)
	_, err = d.svc.Push(ctx)
	requireOK(t, err)
	fresh := d.clone(t)
	requireLocalOnly(t, fresh, "value.txt")
	expectFile(t, d.plan.Bindings[0].Source, "value.txt", "still tracked")
}

func TestWorkspaceRulesRecheckPendingSnapshot(t *testing.T) {
	ctx := t.Context()
	d := initialDevice(t, "flat-v1", "")
	cfg := workspace.DefaultIgnoreConfig("")
	d.ignore = &cfg
	d.open(t)
	d.write(t, "new.dat", "frozen")
	r, err := d.svc.Commit(ctx, "frozen")
	requireOK(t, err)
	requireOK(t, d.svc.IgnoreAdd(ctx, "*.dat"))
	d.open(t)
	if _, err := d.svc.Push(ctx); !errors.Is(err, backup.ErrIgnoreReview) {
		t.Fatalf("sent old commit: %v", err)
	}
	p := approveRules(t, d)
	if len(p.Warnings) == 0 || !strings.Contains(strings.Join(p.Changes, "\n"), "new.dat") {
		t.Fatalf("missing frozen warning: %+v", p)
	}
	d.write(t, "new.dat", "later")
	pushed, err := d.svc.Push(ctx)
	requireOK(t, err)
	if pushed.LocalCommit != r.LocalCommit {
		t.Fatal("rewrote frozen snapshot")
	}
	peer := d.clone(t)
	expectFile(t, peer.plan.Bindings[0].Source, "new.dat", "frozen")
}

func TestWorkspaceRulesIncomingIncludeRequiresLocalReview(t *testing.T) {
	ctx := t.Context()
	d, peer := ignoreDevices(t, "flat-v1", "", func(d *device) { d.write(t, "notes.device", "private") })
	peer.write(t, ".maltignore", "!notes.device\n")
	approveRules(t, peer)
	acceptPeerEdit(t, d, peer)
	_, err := d.svc.Sync(ctx, "")
	requireOK(t, err)
	d.open(t)
	if _, err = d.svc.SyncWithOptions(ctx, "", backup.SyncOptions{Watch: true}); !errors.Is(err, backup.ErrIgnoreReview) {
		t.Fatalf("incoming rules could silently widen uploads: %v", err)
	}
	p, err := d.svc.IgnorePreview(ctx)
	requireOK(t, err)
	if !strings.Contains(strings.Join(p.Changes, "\n"), "notes.device") {
		t.Fatalf("missing included path: %+v", p)
	}
	d.write(t, ".maltignore", "!other.device\n")
	if err := d.svc.IgnoreApprove(ctx, p.Digest); !errors.Is(err, backup.ErrIgnoreReview) {
		t.Fatalf("accepted stale preview: %v", err)
	}
	requireLocalOnly(t, d.clone(t), "notes.device")
}

func TestWorkspaceRulesFilterManualMergeAdditions(t *testing.T) {
	ctx := t.Context()
	d, peer := ignoreDevices(t, "flat-v1", "", func(d *device) {})
	requireOK(t, d.svc.IgnoreAdd(ctx, "extra.txt"))
	approveRules(t, d)
	d, _, merged := conflictCheckout(t, d, peer, true)
	d.open(t)
	for name, value := range map[string]string{"value.txt": "resolved", "private.device": "local", "value.swp": "editor", "chosen.txt": "include"} {
		requireOK(t, os.WriteFile(filepath.Join(merged, name), []byte(value), 0600))
	}
	result, err := d.svc.ResolveConflict(ctx, conflictVersion(t, d), backup.ConflictManual, "manual resolution")
	requireOK(t, err)
	archived, err := d.svc.ArchiveTo(ctx, t.TempDir(), cid.MustParse(result.LocalRoot))
	requireOK(t, err)
	root := filepath.Join(archived, "docs")
	expectFile(t, root, "extra.txt", "independent")
	expectFile(t, root, "value.txt", "resolved")
	expectFile(t, root, "chosen.txt", "include")
	for _, name := range []string{"private.device", "value.swp"} {
		if _, err := os.Stat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("untracked merge scratch file published %s: %v", name, err)
		}
	}
}

func TestWorkspaceRulesMergeRemovesRemoteDirectoryWithoutLocalDataLoss(t *testing.T) {
	ctx := t.Context()
	d, peer := ignoreDevices(t, "flat-v1", "", func(d *device) {
		requireOK(t, os.Mkdir(filepath.Join(d.plan.Bindings[0].Source, "notes"), 0700))
		d.write(t, "notes/shared.txt", "old")
		d.write(t, "notes/local.device", "do not publish")
	})
	notes := filepath.Join(peer.plan.Bindings[0].Source, "notes")
	requireOK(t, os.Remove(filepath.Join(notes, "shared.txt")))
	requireOK(t, os.Remove(notes))
	remote, err := peer.svc.Backup(ctx, "remove notes")
	requireOK(t, err)
	d.write(t, "draft.txt", "mine")
	local, err := d.svc.Sync(ctx, "draft")
	if !errors.Is(err, backup.ErrUnacceptedRoot) || local == nil || local.Push.Result.Status != "branched" {
		t.Fatalf("expected a pending branch: %v %+v", err, local)
	}
	_, err = d.roots.AcceptObserved(d.alias(), cid.MustParse(remote.LocalRoot), "unixfs", "", "test")
	requireOK(t, err)
	resolved, err := d.svc.SyncWithOptions(ctx, "combine", backup.SyncOptions{Watch: true})
	if !errors.Is(err, backup.ErrUnacceptedRoot) || resolved == nil || resolved.Push.Result.Status != "fast_forward" {
		t.Fatalf("did not merge: %v %+v", err, resolved)
	}
	expectFile(t, d.plan.Bindings[0].Source, "notes/local.device", "do not publish")
	fresh := d.clone(t)
	expectFile(t, fresh.plan.Bindings[0].Source, "draft.txt", "mine")
	requireLocalOnly(t, fresh, "notes")
}
