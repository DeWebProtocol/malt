package gateway_test

import (
	"crypto/ed25519"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/application"
	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/gateway"
	"github.com/dewebprotocol/malt-client/node"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-client/transport"
	"github.com/dewebprotocol/malt-client/trust"
	"github.com/dewebprotocol/malt-client/unixfs"
	"github.com/dewebprotocol/malt-client/workspace"
	cid "github.com/ipfs/go-cid"
)

type workspaceKeys struct{}

func (workspaceKeys) ActiveEpoch() uint32 { return 1 }
func (workspaceKeys) BucketKey(epoch uint32, _ string) ([32]byte, error) {
	return [32]byte{15, byte(epoch)}, nil
}

type testLink struct {
	http.RoundTripper
	offline  atomic.Bool
	attempts atomic.Int32
}

func (l *testLink) RoundTrip(r *http.Request) (*http.Response, error) {
	if l.offline.Load() {
		l.attempts.Add(1)
		return nil, errors.New("test offline")
	}
	return l.RoundTripper.RoundTrip(r)
}

type device struct {
	ignore *workspace.IgnoreConfig
	plan   backup.Plan
	dir    string
	key    ed25519.PrivateKey
	link   *testLink
	svc    *backup.PlanService
	roots  *application.Roots
}

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (d *device) open(t *testing.T) {
	t.Helper()
	p := d.plan
	if d.svc != nil {
		requireOK(t, d.svc.Close())
	}
	if d.key == nil {
		_, key, err := ed25519.GenerateKey(nil)
		requireOK(t, err)
		d.key = key
	}
	c, err := transport.New(transport.Options{BaseURL: "https://node.test", HTTPClient: &http.Client{Transport: d.link}, TenantBearerToken: token, BucketID: p.BucketID, CommitKey: d.key, ExpectedBucketFormat: &transport.BucketFormat{Layout: transport.BucketLayout(p.Layout), Encryption: transport.BucketEncryption(p.Encryption)}})
	requireOK(t, err)
	var fs backup.PlanFilesystem
	var keys backup.KeySource
	if p.Plain() {
		fs, err = backup.NewPlainPlanFilesystem(p, unixfs.LayoutKind(p.Layout), c, c, c, c)
	} else {
		keys = workspaceKeys{}
		fs, err = backup.NewPlanFilesystem(c, c, c, c)
	}
	requireOK(t, err)
	store, err := trust.Open(filepath.Join(d.dir, "trust.json"))
	requireOK(t, err)
	d.roots, err = application.NewRoots(store)
	requireOK(t, err)
	ws, err := bucketsync.OpenRemote(filepath.Join(d.dir, "refs.json"), c, p.BucketID)
	requireOK(t, err)
	h, err := backup.NewHistory(filepath.Join(d.dir, "history.json"))
	requireOK(t, err)
	d.svc, err = backup.NewPlanService(backup.PlanServiceOptions{Ignore: d.ignore, Plan: p, Keys: keys, Sync: ws, Roots: d.roots, LockPath: filepath.Join(d.dir, "plan.lock"), History: h, Filesystem: fs})
	requireOK(t, err)
	t.Cleanup(func(s *backup.PlanService) func() { return func() { requireOK(t, s.Close()) } }(d.svc))
}
func (d *device) alias() string { return backup.PlanRootAlias(d.plan.BucketID, d.plan.Branch) }
func (d *device) write(t *testing.T, name, value string) {
	t.Helper()
	requireOK(t, os.WriteFile(filepath.Join(d.plan.Bindings[0].Source, name), []byte(value), 0600))
}
func expectFile(t *testing.T, base, name, value string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(base, name))
	requireOK(t, err)
	if string(body) != value {
		t.Fatalf("%s = %q, want %q", name, body, value)
	}
}

func emptyDevice(t *testing.T, layout, encryption string) *device {
	t.Helper()
	data := memory.New()
	t.Cleanup(func() { requireOK(t, data.Close()) })
	n, err := node.Open(t.Context(), node.Config{KV: data, BucketID: "bkt_docs", Layout: layout, Encryption: encryption})
	requireOK(t, err)
	h, err := gateway.NewHandler(n, token)
	requireOK(t, err)
	now := time.Now().UTC()
	plan := backup.Plan{ID: "plan-a", Name: "docs", BucketID: n.BucketID(), Layout: layout, Encryption: encryption, Branch: "main", CreatedAt: now, UpdatedAt: now, Enabled: true, Bindings: []backup.Binding{{ID: "binding", Name: "docs", PathName: "docs", Source: t.TempDir(), CreatedAt: now}}}
	d := &device{plan: plan, dir: t.TempDir(), link: &testLink{RoundTripper: roundTrip{h}}}
	d.open(t)
	return d
}

func initialDevice(t *testing.T, layout, encryption string) *device {
	t.Helper()
	d := emptyDevice(t, layout, encryption)
	d.write(t, "value.txt", "first")
	r, err := d.svc.Sync(t.Context(), "first")
	if !errors.Is(err, backup.ErrUnacceptedRoot) || r == nil {
		t.Fatalf("bootstrap: %v", err)
	}
	_, err = d.roots.AcceptCandidate(d.alias(), cid.MustParse(r.LocalRoot), "test")
	requireOK(t, err)
	_, err = d.svc.Sync(t.Context(), "")
	requireOK(t, err)
	return d
}

func TestWorkspaceOfflineCommitSurvivesRestart(t *testing.T) {
	for _, mode := range []struct{ layout, enc string }{{"flat-v1", ""}, {"rooted-v1", ""}, {"flat-v1", "e2ee"}} {
		t.Run(mode.layout+mode.enc, func(t *testing.T) {
			ctx := t.Context()
			d := initialDevice(t, mode.layout, mode.enc)
			d.link.offline.Store(true)
			d.open(t)
			d.write(t, "value.txt", "committed")
			r, err := d.svc.Commit(ctx, "offline")
			requireOK(t, err)
			if !r.Pending || r.LocalCommit == "" {
				t.Fatalf("missing signed commit: %+v", r)
			}
			d.write(t, "value.txt", "later")
			d.open(t)
			status, err := d.svc.WorkspaceStatus(ctx)
			requireOK(t, err)
			if !status.Pending || status.LocalCommit != r.LocalCommit || len(status.Changes) != 1 || status.Changes[0].Path != "value.txt" || status.Changes[0].Status != "modified" || d.link.attempts.Load() != 0 {
				t.Fatalf("offline status=%+v requests=%d", status, d.link.attempts.Load())
			}
			if _, err = d.svc.Push(ctx); err == nil {
				t.Fatal("disconnected push succeeded")
			}
			d.link.offline.Store(false)
			d.open(t)
			pushed, err := d.svc.Push(ctx)
			requireOK(t, err)
			if pushed.Push.Result.Commit.ID != r.LocalCommit || pushed.Pending {
				t.Fatalf("push changed the signed snapshot: %+v", pushed)
			}
			archived, err := d.svc.ArchiveTo(ctx, t.TempDir(), cid.MustParse(r.LocalRoot))
			requireOK(t, err)
			expectFile(t, filepath.Join(archived, "docs"), "value.txt", "committed")
			expectFile(t, d.plan.Bindings[0].Source, "value.txt", "later")
		})
	}
}

func (d *device) clone(t *testing.T) *device {
	ctx := t.Context()
	fresh, err := backup.NewRestorePlan(d.plan.BucketID, d.plan.Name, "main")
	requireOK(t, err)
	fresh.Layout, fresh.Encryption = d.plan.Layout, d.plan.Encryption
	peer := &device{plan: fresh, dir: t.TempDir(), link: d.link}
	peer.open(t)
	head, err := peer.svc.Fetch(ctx)
	requireOK(t, err)
	_, err = peer.roots.AcceptObserved(peer.alias(), cid.MustParse(head.Root), "unixfs", "", "test")
	requireOK(t, err)
	installed, err := peer.svc.RestoreBranchTo(ctx, filepath.Join(peer.dir, "local"), false)
	requireOK(t, err)
	peer.plan = installed.Plan
	peer.open(t)
	_, err = peer.svc.RecordRestoredBaseline(ctx, installed)
	requireOK(t, err)
	return peer
}

func TestWorkspaceRejectedFetchCannotRebaseUnseenEdits(t *testing.T) {
	for _, enc := range []string{"", "e2ee"} {
		t.Run("flat"+enc, func(t *testing.T) {
			ctx := t.Context()
			d := initialDevice(t, "flat-v1", enc)
			peer := d.clone(t)
			initial, err := d.svc.WorkspaceStatus(ctx)
			requireOK(t, err)
			peer.write(t, "value.txt", "second")
			b, err := peer.svc.Backup(ctx, "second")
			requireOK(t, err)
			if _, err = d.svc.Sync(ctx, ""); !errors.Is(err, backup.ErrUnacceptedRoot) {
				t.Fatalf("unaccepted sync: %v", err)
			}
			st, err := d.svc.WorkspaceStatus(ctx)
			requireOK(t, err)
			if st.Base != initial.Base || st.Remote.Root != b.LocalRoot {
				t.Fatal("failed checkout moved local base")
			}
			if d.plan.Plain() {
				// Native UnixFS has no device permission bits. A local file
				// may be 0644 even though a restored temporary file is 0600.
				requireOK(t, os.Chmod(filepath.Join(d.plan.Bindings[0].Source, "value.txt"), 0644))
			}
			d.write(t, "local.txt", "mine")
			r, err := d.svc.Sync(ctx, "add")
			if !errors.Is(err, backup.ErrUnacceptedRoot) || r == nil || r.Push.Result.Status != "branched" || r.Base != initial.Base {
				t.Fatalf("edit did not branch from original base: %+v err=%v", r, err)
			}
			head, err := d.svc.Fetch(ctx)
			requireOK(t, err)
			if head.Root != b.LocalRoot {
				t.Fatal("remote edit reverted")
			}
			_, err = d.roots.AcceptObserved(d.alias(), cid.MustParse(head.Root), "unixfs", "", "test")
			requireOK(t, err)
			merged, err := d.svc.SyncWithOptions(ctx, "combine", backup.SyncOptions{Watch: true})
			if !errors.Is(err, backup.ErrUnacceptedRoot) || merged == nil || merged.Base != head.Head || merged.Push.Result.Status != "fast_forward" {
				t.Fatalf("independent files did not merge: %v, %+v", err, merged)
			}
			expectFile(t, d.plan.Bindings[0].Source, "value.txt", "second")
			expectFile(t, d.plan.Bindings[0].Source, "local.txt", "mine")
		})
	}
}

func conflictingDevices(t *testing.T, extraRemote bool) (*device, *device, string) {
	t.Helper()
	d := initialDevice(t, "flat-v1", "")
	return conflictCheckout(t, d, d.clone(t), extraRemote)
}

func conflictCheckout(t *testing.T, d, peer *device, extraRemote bool) (*device, *device, string) {
	t.Helper()
	ctx := t.Context()
	d.write(t, "value.txt", "mine")
	if _, err := d.svc.ResolveConflict(ctx, "absent", backup.ConflictKeepRemote, ""); !errors.Is(err, backup.ErrBackupConflict) {
		t.Fatal("accepted a resolution without a conflict")
	}
	expectFile(t, d.plan.Bindings[0].Source, "value.txt", "mine")
	peer.write(t, "value.txt", "second")
	if extraRemote {
		peer.write(t, "extra.txt", "independent")
	}
	b, err := peer.svc.Backup(ctx, "second")
	requireOK(t, err)
	_, err = peer.roots.AcceptCandidate(peer.alias(), cid.MustParse(b.LocalRoot), "test")
	requireOK(t, err)
	if _, err = d.svc.Sync(ctx, "edit"); !errors.Is(err, backup.ErrUnacceptedRoot) {
		t.Fatal(err)
	}
	_, err = d.roots.AcceptObserved(d.alias(), cid.MustParse(b.LocalRoot), "unixfs", "", "test")
	requireOK(t, err)
	_, err = d.svc.SyncWithOptions(ctx, "merge", backup.SyncOptions{Watch: true})
	var conflict *backup.ManualMergeError
	if !errors.As(err, &conflict) {
		t.Fatalf("no manual checkout: %v", err)
	}
	merged := filepath.Join(conflict.Checkout.Path, d.plan.Bindings[0].ID, "merged")
	return d, peer, merged
}

func TestWorkspaceManualResolutionCanRestoreOriginalContent(t *testing.T) {
	ctx := t.Context()
	d, _, merged := conflictingDevices(t, false)
	requireOK(t, os.WriteFile(filepath.Join(merged, "value.txt"), []byte("first"), 0600))
	resolved, err := d.svc.ResolveConflict(ctx, conflictVersion(t, d), backup.ConflictManual, "restore original")
	requireOK(t, err)
	if resolved.Skipped || resolved.Push.Result.Status != "fast_forward" {
		t.Fatalf("resolution equal to the old base was skipped: %+v", resolved)
	}
	head, err := d.svc.Fetch(ctx)
	requireOK(t, err)
	if head.Root != resolved.LocalRoot || head.CommitID != resolved.LocalCommit {
		t.Fatal("resolution was not published")
	}
	expectFile(t, d.plan.Bindings[0].Source, "value.txt", "first")
}

func TestWorkspaceResolutionRequiresCurrentConflict(t *testing.T) {
	ctx := t.Context()
	d, peer, merged := conflictingDevices(t, false)
	requireOK(t, os.WriteFile(filepath.Join(merged, "value.txt"), []byte("reconciled"), 0600))
	peer.write(t, "value.txt", "third")
	next, err := peer.svc.Backup(ctx, "advance")
	requireOK(t, err)
	_, err = d.svc.Fetch(ctx)
	requireOK(t, err)
	_, err = d.roots.AcceptObserved(d.alias(), cid.MustParse(next.LocalRoot), "unixfs", "", "test")
	requireOK(t, err)
	if _, err = d.svc.ResolveConflict(ctx, conflictVersion(t, d), backup.ConflictManual, "stale"); !errors.Is(err, backup.ErrBackupConflict) {
		t.Fatalf("stale resolution: %v", err)
	}
	expectFile(t, merged, "value.txt", "reconciled")
	expectFile(t, d.plan.Bindings[0].Source, "value.txt", "mine")
	head, err := d.svc.Fetch(ctx)
	requireOK(t, err)
	if head.Root != next.LocalRoot {
		t.Fatal("stale resolution replaced the new remote version")
	}
}

func TestWorkspaceManualResolutionLeavesIndependentChanges(t *testing.T) {
	ctx := t.Context()
	d, _, merged := conflictingDevices(t, true)
	expectFile(t, merged, "extra.txt", "independent")
	requireOK(t, os.WriteFile(filepath.Join(merged, "value.txt"), []byte("reconciled"), 0600))
	r, err := d.svc.ResolveConflict(ctx, conflictVersion(t, d), backup.ConflictManual, "resolve")
	requireOK(t, err)
	archived, err := d.svc.ArchiveTo(ctx, t.TempDir(), cid.MustParse(r.LocalRoot))
	requireOK(t, err)
	expectFile(t, filepath.Join(archived, "docs"), "value.txt", "reconciled")
	expectFile(t, filepath.Join(archived, "docs"), "extra.txt", "independent")
}

func TestWorkspaceResolutionResumesAfterFailedStaging(t *testing.T) {
	ctx := t.Context()
	d, _, _ := conflictingDevices(t, false)
	accepted, err := d.svc.Fetch(ctx)
	requireOK(t, err)
	// Simulate a volume that cannot save a new index after selecting
	// the local tree. The prior resolution must survive the restart.
	index := filepath.Join(d.dir, "plan.lock.index")
	requireOK(t, os.Rename(index, index+".held"))
	requireOK(t, os.WriteFile(index, []byte("unavailable"), 0600))
	if _, err := d.svc.ResolveConflict(ctx, conflictVersion(t, d), backup.ConflictKeepLocal, "mine"); err == nil {
		t.Fatal("staging unexpectedly succeeded")
	}
	requireOK(t, os.Remove(index))
	requireOK(t, os.Rename(index+".held", index))
	d.open(t)
	r, err := d.svc.Backup(ctx, "retry resolution")
	requireOK(t, err)
	if r.Base != accepted.Head || r.Push.Result.Status != "fast_forward" {
		t.Fatalf("resumed with wrong parent: %+v", r)
	}
	expectFile(t, d.plan.Bindings[0].Source, "value.txt", "mine")
}

func TestWorkspaceEncryptedBindingAddedAfterInitialPublication(t *testing.T) {
	ctx := t.Context()
	d := initialDevice(t, "flat-v1", "e2ee")
	other := t.TempDir()
	requireOK(t, os.WriteFile(filepath.Join(other, "next.txt"), []byte("next"), 0600))
	d.plan.Bindings = append(d.plan.Bindings, backup.Binding{ID: "more", Name: "more", PathName: "more", Source: other, CreatedAt: time.Now().UTC()})
	d.open(t)
	r, err := d.svc.Backup(ctx, "add second binding")
	requireOK(t, err)
	archived, err := d.svc.ArchiveTo(ctx, t.TempDir(), cid.MustParse(r.LocalRoot))
	requireOK(t, err)
	expectFile(t, filepath.Join(archived, "docs"), "value.txt", "first")
	expectFile(t, filepath.Join(archived, "more"), "next.txt", "next")
}
