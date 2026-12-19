package gateway_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/workspace"
	cid "github.com/ipfs/go-cid"
)

// Only the first device excludes *.device. The other device can therefore
// publish a tracked path that conflicts with an untracked local file.
func ignoreDevices(t *testing.T, layout, enc string, seed func(*device)) (*device, *device) {
	t.Helper()
	d := initialDevice(t, layout, enc)
	cfg := workspace.DefaultIgnoreConfig(filepath.Join(d.dir, "global.ignore"))
	requireOK(t, os.WriteFile(cfg.GlobalFile, []byte(workspace.DefaultIgnoreRules+"\n*.device\n"), 0600))
	d.ignore = &cfg
	d.open(t)
	seed(d)
	result, err := d.svc.Backup(t.Context(), "seed workspace")
	requireOK(t, err)
	if !result.Skipped {
		_, err = d.roots.AcceptCandidate(d.alias(), cid.MustParse(result.LocalRoot), "test")
		requireOK(t, err)
	}
	peer := d.clone(t)
	peerCfg := workspace.DefaultIgnoreConfig("")
	peer.ignore = &peerCfg
	peer.open(t)
	return d, peer
}

// Accept the exact peer commit without changing the local edit base.
func acceptPeerEdit(t *testing.T, d, peer *device) bucketsync.Head {
	t.Helper()
	ctx := t.Context()
	pushed, err := peer.svc.Backup(ctx, "peer edit")
	requireOK(t, err)
	head, err := d.svc.Fetch(ctx)
	requireOK(t, err)
	if pushed.Skipped || pushed.Push.Result.Status != "fast_forward" || head.Root != pushed.LocalRoot || head.CommitID != pushed.LocalCommit {
		t.Fatalf("unexpected peer publication: %+v, head %+v", pushed, head)
	}
	_, err = d.roots.AcceptObserved(d.alias(), cid.MustParse(head.Root), "unixfs", "", "test")
	requireOK(t, err)
	return head.Head
}

func requireLocalOnly(t *testing.T, d *device, name string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(d.plan.Bindings[0].Source, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %q absent from other device: %v", name, err)
	}
}

func expectBlockedCheckout(t *testing.T, d *device, head bucketsync.Head, want error) {
	t.Helper()
	ctx := t.Context()
	before, err := d.svc.WorkspaceStatus(ctx)
	requireOK(t, err)
	if before.Base == head || before.Remote != head || len(before.Changes) != 0 {
		t.Fatalf("unexpected checkout inputs: %+v", before)
	}
	if _, err := d.svc.SyncWithOptions(ctx, "", backup.SyncOptions{Watch: true}); !errors.Is(err, want) {
		t.Fatalf("workspace checkout error = %v, want %v", err, want)
	}
	d.open(t)
	after, err := d.svc.WorkspaceStatus(ctx)
	requireOK(t, err)
	if after.Base != before.Base || after.LocalRoot != before.LocalRoot || after.Remote != head || after.Pending {
		t.Fatalf("blocked checkout advanced the workspace: %+v", after)
	}
}

func TestWorkspaceIgnorePreservesLocalFilesBelowDeletedDirectory(t *testing.T) {
	for _, mode := range []struct{ layout, enc string }{{"flat-v1", ""}, {"rooted-v1", ""}, {"flat-v1", "e2ee"}} {
		t.Run(mode.layout+mode.enc, func(t *testing.T) {
			ctx := t.Context()
			d, peer := ignoreDevices(t, mode.layout, mode.enc, func(d *device) {
				requireOK(t, os.Mkdir(filepath.Join(d.plan.Bindings[0].Source, "notes"), 0700))
				d.write(t, "notes/shared.txt", "shared")
				d.write(t, "notes/local.device", "only here")
				d.write(t, "root.device", "also private")
			})
			requireLocalOnly(t, peer, "notes/local.device")
			requireLocalOnly(t, peer, "root.device")
			notes := filepath.Join(peer.plan.Bindings[0].Source, "notes")
			requireOK(t, os.Remove(filepath.Join(notes, "shared.txt")))
			requireOK(t, os.Remove(notes))
			peer.write(t, "value.txt", "second")
			head := acceptPeerEdit(t, d, peer)
			_, err := d.svc.SyncWithOptions(ctx, "", backup.SyncOptions{Watch: true})
			requireOK(t, err)
			source := d.plan.Bindings[0].Source
			expectFile(t, source, "value.txt", "second")
			expectFile(t, source, "notes/local.device", "only here")
			expectFile(t, source, "root.device", "also private")
			requireLocalOnly(t, d, "notes/shared.txt")

			// The remaining directory is a local container. A later scan
			// must not resurrect it as an empty directory on the remote.
			d.open(t)
			status, err := d.svc.WorkspaceStatus(ctx)
			requireOK(t, err)
			if status.Base != head || status.LocalRoot != head.Root || len(status.Changes) != 0 {
				t.Fatalf("dirty after checkout: %+v", status)
			}
			result, err := d.svc.Backup(ctx, "verify clean")
			requireOK(t, err)
			if !result.Skipped {
				t.Fatal("republished container for ignored files")
			}

			// Reuse that local container when a peer recreates the
			// directory with a different, non-colliding file.
			_, err = peer.roots.AcceptCandidate(peer.alias(), cid.MustParse(head.Root), "test")
			requireOK(t, err)
			requireOK(t, os.Mkdir(notes, 0700))
			peer.write(t, "notes/new.txt", "recreated")
			acceptPeerEdit(t, d, peer)
			_, err = d.svc.Sync(ctx, "")
			requireOK(t, err)
			expectFile(t, source, "notes/new.txt", "recreated")
			expectFile(t, source, "notes/local.device", "only here")
			status, err = d.svc.WorkspaceStatus(ctx)
			requireOK(t, err)
			if len(status.Changes) != 0 {
				t.Fatalf("recreated container did not settle: %+v", status)
			}
		})
	}
}

func TestWorkspaceIgnoreRejectsIncomingCollisions(t *testing.T) {
	for _, tc := range []struct{ name, local, incoming string }{
		{"same path", "local.device", "local.device"},
		{"replace directory", "notes/local.device", "notes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, peer := ignoreDevices(t, "flat-v1", "", func(d *device) {
				if tc.incoming == "notes" {
					requireOK(t, os.Mkdir(filepath.Join(d.plan.Bindings[0].Source, "notes"), 0700))
					d.write(t, "notes/shared.txt", "original")
				}
				d.write(t, tc.local, "private")
			})
			requireLocalOnly(t, peer, tc.local)
			if tc.incoming == "notes" {
				dir := filepath.Join(peer.plan.Bindings[0].Source, "notes")
				requireOK(t, os.Remove(filepath.Join(dir, "shared.txt")))
				requireOK(t, os.Remove(dir))
			}
			peer.write(t, tc.incoming, "remote")
			peer.write(t, "value.txt", "peer version")
			head := acceptPeerEdit(t, d, peer)
			expectBlockedCheckout(t, d, head, backup.ErrBackupConflict)
			source := d.plan.Bindings[0].Source
			expectFile(t, source, tc.local, "private")
			expectFile(t, source, "value.txt", "first")
			if tc.incoming == "notes" {
				expectFile(t, source, "notes/shared.txt", "original")
			}

			// The user moved the local file away. The incoming path is now
			// tracked, even if its name matches this device's ignore rule.
			requireOK(t, os.Rename(filepath.Join(source, tc.local), filepath.Join(d.dir, "rescued")))
			_, err := d.svc.Sync(t.Context(), "retry")
			requireOK(t, err)
			expectFile(t, source, tc.incoming, "remote")
			expectFile(t, d.dir, "rescued", "private")
			d.write(t, tc.incoming, "tracked edit")
			st, err := d.svc.WorkspaceStatus(t.Context())
			requireOK(t, err)
			if st.Base != head || len(st.Changes) != 1 || st.Changes[0].Path != tc.incoming || st.Changes[0].Status != "modified" {
				t.Fatalf("ignored a tracked path: %+v", st)
			}
		})
	}
}

func TestWorkspaceOfficeLockDefersRemoteCheckoutUntilClose(t *testing.T) {
	const owner = "~$cument.docx"
	d, peer := ignoreDevices(t, "flat-v1", "", func(d *device) {
		d.write(t, "Document.docx", "saved locally")
		d.write(t, owner, "local editor")
	})
	requireLocalOnly(t, peer, owner)
	expectFile(t, peer.plan.Bindings[0].Source, "Document.docx", "saved locally")
	peer.write(t, "Document.docx", "peer edit")
	head := acceptPeerEdit(t, d, peer)
	expectBlockedCheckout(t, d, head, workspace.ErrOfficeBusy)
	source := d.plan.Bindings[0].Source
	expectFile(t, source, "Document.docx", "saved locally")
	expectFile(t, source, owner, "local editor")
	requireOK(t, os.Remove(filepath.Join(source, owner))) // Office closes the document.
	_, err := d.svc.SyncWithOptions(t.Context(), "", backup.SyncOptions{Watch: true})
	requireOK(t, err)
	expectFile(t, source, "Document.docx", "peer edit")
	st, err := d.svc.WorkspaceStatus(t.Context())
	requireOK(t, err)
	if st.Base != head || len(st.Changes) != 0 {
		t.Fatalf("retry did not install the accepted version: %+v", st)
	}
}
