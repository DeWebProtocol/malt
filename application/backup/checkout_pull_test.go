package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/policy"
	encryptedfs "github.com/dewebprotocol/malt-client/unixfs/encrypted"
	"github.com/dewebprotocol/malt-client/workspace"
	cid "github.com/ipfs/go-cid"
)

func pullFixture(t *testing.T, layout string) (*PlanService, *fakeSync, *recordingPlanRootPolicy, *inspectingPlanFilesystem, string) {
	t.Helper()
	s, remote, roots, fs, path := watchFixture(t)
	s.plan.Layout = layout
	roots.accepted = fs.root
	if _, err := s.Sync(t.Context(), "initial"); err != nil {
		t.Fatal(err)
	}
	*fs.order = nil
	next := cid.MustParse("bafkreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku")
	view := *fs.datasets[fs.root.String()]
	view.root = next
	fs.datasets[next.String()] = &view
	fs.snapshots["bind-a"] = "remote"
	remote.workspace.Remote = bucketsync.Head{Root: next.String(), CommitID: "incoming", Revision: 3}
	return s, remote, roots, fs, filepath.Dir(path)
}

func TestCheckoutRequiresFetchedAcceptedHead(t *testing.T) {
	s, remote, roots, fs, dir := pullFixture(t, "flat-v1")
	base, expected := remote.workspace.Base, remote.workspace.Remote
	if _, err := s.Pull(t.Context()); !errors.Is(err, ErrUnacceptedRoot) || !slices.Contains(*fs.order, "observe") {
		t.Fatalf("pull without acceptance: %v, %v", err, *fs.order)
	}
	assertTreeValue(t, dir, "original")
	roots.accepted = cid.MustParse(expected.Root)
	*fs.order = nil
	stale := expected
	stale.Revision--
	if _, err := s.Checkout(t.Context(), stale); !errors.Is(err, ErrBackupConflict) || remote.workspace.Base != base {
		t.Fatalf("stale checkout: %v, %+v", err, remote.workspace)
	}
	got, err := s.Checkout(t.Context(), expected)
	if err != nil || got.LocalCommit != expected.CommitID || remote.workspace.Base != expected || slices.Contains(*fs.order, "observe") || slices.Contains(*fs.order, "push") {
		t.Fatalf("checkout: %+v, %v, %v", got, err, *fs.order)
	}
	assertTreeValue(t, dir, "remote")
	fs.onRestore = func() { t.Fatal("unchanged root downloaded again") }
	remote.workspace.Remote.CommitID = "same-content"
	remote.workspace.Remote.Revision++
	got, err = s.Pull(t.Context())
	if err != nil || !got.Skipped || got.LocalCommit != "same-content" || remote.workspace.Base != remote.workspace.Remote {
		t.Fatalf("update head with same root: %+v, %v", got, err)
	}
}

func TestPullStartsMirrorOnlyInEmptyDirectory(t *testing.T) {
	_, origin, _, source, _ := pullFixture(t, "flat-v1")
	s, remote, roots, _, path := watchFixture(t)
	s.plan.Layout = "flat-v1"
	s.filesystem = source
	var err error
	s.policy, err = (policy.Catalog{}).Resolve(policy.Mirror, policy.Options{})
	if err != nil {
		t.Fatal(err)
	}
	remote.workspace.Initialized = false
	if _, err := s.Sync(t.Context(), ""); !errors.Is(err, ErrBackupConflict) {
		t.Fatalf("untracked changes should block initial mirror: %v", err)
	}
	assertTreeValue(t, filepath.Dir(path), "original")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if result, err := s.Sync(t.Context(), ""); err != nil || !result.Skipped || result.LocalRoot != "" {
		t.Fatalf("empty remote: %+v, %v", result, err)
	}
	remote.workspace.Remote = origin.workspace.Remote
	roots.accepted = cid.MustParse(remote.workspace.Remote.Root)
	got, err := s.Sync(t.Context(), "")
	if err != nil || got.Skipped || !remote.workspace.Initialized || remote.workspace.Base != remote.workspace.Remote ||
		slices.Contains(*remote.order, "push") || slices.Contains(*remote.order, "stage") {
		t.Fatalf("initial mirror: %+v, %v, %v", got, err, *remote.order)
	}
	assertTreeValue(t, filepath.Dir(path), "remote")
}

func TestPullAndManualConflictRespectPolicy(t *testing.T) {
	s, remote, _, _, _ := watchFixture(t)
	var err error
	s.policy, err = (policy.Catalog{}).Resolve(policy.Backup, policy.Options{})
	if err != nil {
		t.Fatal(err)
	}
	expected := bucketsync.Head{CommitID: "incoming", Root: "bafkqaaa", Revision: 1}
	if _, err := s.Pull(t.Context()); err == nil {
		t.Fatal("pull allowed under backup policy")
	}
	if _, err := s.Checkout(t.Context(), expected); err == nil {
		t.Fatal("checkout allowed under backup policy")
	}
	for _, mode := range []ConflictResolution{ConflictManual, ConflictKeepRemote} {
		if _, err := s.ResolveConflict(t.Context(), "blocked", mode, ""); !errors.Is(err, policy.ErrForbidden) {
			t.Fatalf("%s allowed under backup policy", mode)
		}
	}
	s.policy, err = (policy.Catalog{}).Resolve(policy.Mirror, policy.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []ConflictResolution{ConflictManual, ConflictKeepLocal} {
		if _, err := s.ResolveConflict(t.Context(), "blocked", mode, ""); !errors.Is(err, policy.ErrForbidden) {
			t.Fatalf("%s allowed under mirror policy", mode)
		}
	}
	if len(*remote.order) != 0 {
		t.Fatalf("policy block should precede any remote actions: %v", *remote.order)
	}
}

func TestPullProtectsLocalChangesAndPendingCommit(t *testing.T) {
	s, remote, roots, fs, dir := pullFixture(t, "rooted-v1")
	roots.accepted = cid.MustParse(remote.workspace.Remote.Root)
	base := remote.workspace.Base
	remote.workspace.Stashes = []bucketsync.Stash{{Status: "pending"}}
	if _, err := s.Pull(t.Context()); !errors.Is(err, ErrPendingWorkspace) {
		t.Fatalf("pending work: %v", err)
	}
	remote.workspace.Stashes = nil
	fs.onRestore = func() { writeTreeValue(t, dir, "late edit") }
	if _, err := s.Pull(t.Context()); err == nil {
		t.Fatal("pull overwrote an edit made during download")
	}
	fs.onRestore = func() { t.Fatal("started a download with local changes") }
	if _, err := s.Pull(t.Context()); !errors.Is(err, ErrBackupConflict) {
		t.Fatalf("local changes: %v", err)
	}
	assertTreeValue(t, dir, "late edit")
	if remote.workspace.Base != base || slices.Contains(*fs.order, "stage") || slices.Contains(*fs.order, "push") {
		t.Fatalf("pull advanced the base or published changes: %v, %+v", *fs.order, remote.workspace)
	}
}

type interruptCheckout struct{ *recordingPlanRootPolicy }

func (p interruptCheckout) CompleteIfAccepted(alias string, expected cid.Cid, operation func() error) (bool, error) {
	matched, err := p.recordingPlanRootPolicy.CompleteIfAccepted(alias, expected, operation)
	if matched && err == nil {
		return true, context.Canceled
	}
	return matched, err
}

func TestPullResumesAfterInstallBeforeBaseUpdate(t *testing.T) {
	for _, layout := range []string{"flat-v1", "rooted-v1", ""} {
		t.Run(layout, func(t *testing.T) {
			s, remote, roots, fs, dir := pullFixture(t, layout)
			base := remote.workspace.Base
			roots.accepted = cid.MustParse(remote.workspace.Remote.Root)
			s.roots = interruptCheckout{roots}
			if _, err := s.Pull(t.Context()); !errors.Is(err, context.Canceled) || remote.workspace.Base != base {
				t.Fatalf("expected interruption before base update: %v, %+v", err, remote.workspace)
			}
			assertTreeValue(t, dir, "remote")
			s.roots = roots
			history, err := NewHistory(s.history.path)
			if err != nil {
				t.Fatal(err)
			}
			s.history = history
			state, err := s.WorkspaceStatus(t.Context())
			if err != nil || !state.CheckoutPending || state.LocalCommit != "incoming" || len(state.Changes) != 0 {
				t.Fatalf("interrupted checkout status: %+v, %v", state, err)
			}
			writeTreeValue(t, dir, "edited after install")
			*fs.order = nil
			fs.onRestore = func() { t.Fatal("interrupted checkout downloaded twice") }
			got, err := s.Sync(t.Context(), "")
			if err != nil || got.CheckoutPending || remote.workspace.Base != remote.workspace.Remote || slices.Contains(*fs.order, "push") {
				t.Fatalf("resume: %+v, %v, %v", got, err, *fs.order)
			}
			assertTreeValue(t, dir, "edited after install")
			state, err = s.WorkspaceStatus(t.Context())
			if err != nil || state.CheckoutPending || len(state.Changes) != 1 {
				t.Fatalf("edit not retained: %+v, %v", state, err)
			}
		})
	}
}

type incomingIgnoredFile struct{ *inspectingPlanFilesystem }

func (f incomingIgnoredFile) RestoreBindingRoot(ctx context.Context, dataset *PlanDataset, id string, root *os.Root, keys encryptedfs.KeyResolver) error {
	if err := f.inspectingPlanFilesystem.RestoreBindingRoot(ctx, dataset, id, root, keys); err != nil {
		return err
	}
	return root.WriteFile("remote.swp", []byte("tracked elsewhere"), 0600)
}

func TestCheckoutUsesInterruptedInstallIndexForIgnoredPaths(t *testing.T) {
	s, remote, roots, fs, path := watchFixture(t)
	s.plan.Layout = "flat-v1"
	s.filesystem = incomingIgnoredFile{fs}
	merged := cid.MustParse("bafkreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku")
	r := &observedPushSync{fakeSync: remote, status: "merged", head: bucketsync.Head{Root: merged.String(), CommitID: "merged", Revision: 3}, advanceErr: context.Canceled}
	s.sync = r
	roots.accepted = merged
	r.onPush = func() {
		s.ignore = &workspace.IgnoreConfig{}
		view := *fs.datasets[fs.root.String()]
		view.root = merged
		fs.datasets[merged.String()] = &view
		fs.snapshots["bind-a"] = "remote"
	}
	if _, err := s.Sync(t.Context(), ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected interruption: %v", err)
	}
	assertTreeValue(t, filepath.Dir(path), "remote")
	check, err := s.IgnoreCheck(t.Context(), "", "remote.swp")
	if err != nil || !check.Tracked || check.Ignored {
		t.Fatalf("missing interrupted index: %+v, %v", check, err)
	}
	preview, err := s.IgnorePreview(t.Context())
	if err != nil || preview.Ignored != 0 || preview.Included != 2 {
		t.Fatalf("ignore preview uses wrong index: %+v, %v", preview, err)
	}
	r.advanceErr = nil
	next := cid.MustParse("bafkqaaa")
	view := *fs.datasets[fs.root.String()]
	view.root = next
	fs.datasets[next.String()] = &view
	fs.snapshots["bind-a"] = "newer"
	remote.workspace.Remote = bucketsync.Head{Root: next.String(), CommitID: "next", Revision: 4}
	roots.accepted = next
	*fs.order = nil
	got, err := s.Sync(t.Context(), "")
	if err != nil || got.CheckoutPending || got.LocalCommit != "next" || slices.Contains(*fs.order, "push") {
		t.Fatalf("resume with newer head: %+v, %v, %v", got, err, *fs.order)
	}
	assertTreeValue(t, filepath.Dir(path), "newer")
}

func TestManualResolutionRequiresExistingMergedTree(t *testing.T) {
	s, _, roots, fs, path := watchFixture(t)
	s.plan.Layout = "flat-v1"
	roots.accepted = fs.root
	checkout := &ConflictCheckout{Path: filepath.Join(s.lockPath+".conflicts", "example")}
	versions := filepath.Join(checkout.Path, safeID(s.plan.Bindings[0].ID))
	writeMergeTree(t, filepath.Join(versions, "local"), map[string]string{"value.txt": "original"})
	if _, err := s.installManualConflictCheckout(t.Context(), fs.root, checkout); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing merged input: %v", err)
	}
	assertTreeValue(t, filepath.Dir(path), "original")
	writeMergeTree(t, filepath.Join(versions, "merged"), nil)
	if _, err := s.installManualConflictCheckout(t.Context(), fs.root, checkout); err != nil {
		t.Fatalf("explicitly empty resolution failed: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("explicit deletion: %v", err)
	}
}

func TestMergeCannotDropRemoteBindings(t *testing.T) {
	s, remote, roots, fs, dir := pullFixture(t, "")
	before := remote.workspace.Base
	roots.accepted = cid.MustParse(remote.workspace.Remote.Root)
	remote.workspace.Stashes = []bucketsync.Stash{{
		ID: "conflict", Status: "branched", Base: before, CandidateRoot: fs.root.String(),
	}}
	view := fs.datasets[remote.workspace.Remote.Root]
	view.manifest.Bindings = append(view.manifest.Bindings, encryptedfs.BindingManifest{
		ID: "bind-b", Name: "another", PathName: "another",
	})
	version := s.conflictVersion(remote.workspace)
	if version == "" {
		t.Fatal("missing conflict version")
	}
	if _, err := s.Merge(t.Context(), version, ""); !errors.Is(err, ErrBackupConflict) {
		t.Fatalf("incomplete workspace merged: %v", err)
	}
	for _, resolution := range []ConflictResolution{ConflictKeepLocal, ConflictManual} {
		if _, err := s.ResolveConflict(t.Context(), version, resolution, ""); !errors.Is(err, ErrBackupConflict) {
			t.Fatalf("resolution %s skipped manifest check: %v", resolution, err)
		}
	}
	if remote.workspace.Base != before || len(remote.workspace.Stashes) != 1 || slices.Contains(*fs.order, "push") || slices.Contains(*fs.order, "resolve-branched") {
		t.Fatalf("mismatch changed the base or consumed the conflict: %+v, %v", remote.workspace, *fs.order)
	}
	assertTreeValue(t, dir, "original")
}

func TestMirrorFinishesInterruptedKeepRemote(t *testing.T) {
	s, remote, roots, fs, dir := pullFixture(t, "flat-v1")
	s.policy, _ = (policy.Catalog{}).Resolve(policy.Mirror, policy.Options{})
	roots.accepted = cid.MustParse(remote.workspace.Remote.Root)
	result, err := s.Pull(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	result.Base = remote.workspace.Remote
	pending := PendingBackup{
		BucketID: s.plan.BucketID, PlanID: s.plan.ID, StashID: "resolved", PushID: "push_resolved", CreatedAt: time.Now().UTC(), Resolution: result,
		Result: Result{PlanID: s.plan.ID, Source: s.plan.ID, CandidateRoot: fs.root.String()},
	}
	if err := s.history.SetPending(pending); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pull(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p, err := s.history.Pending(); err != nil || p != nil || slices.Contains(*fs.order, "push") {
		t.Fatalf("pending %v, error %v, ops %v", p, err, *fs.order)
	}
	assertTreeValue(t, dir, "remote")
}
