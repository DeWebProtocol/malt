package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/workspace"
	cid "github.com/ipfs/go-cid"
)

// Stand in for a verified receipt and independently observed remote refs.
type observedPushSync struct {
	*fakeSync
	status     string
	head       bucketsync.Head
	onPush     func()
	fetchError string
	advanceErr error
}

func (r *observedPushSync) AdvanceBase(base, observed bucketsync.Head) error {
	if err := r.fakeSync.AdvanceBase(base, observed); err != nil {
		return err
	}
	return r.advanceErr
}

func (r *observedPushSync) Push(_ context.Context, candidate, _ cid.Cid, _ string) (bucketsync.PushOutcome, error) {
	r.record("push")
	if r.onPush != nil {
		r.onPush()
	}
	r.workspace.BucketID = "bucket-a"
	r.workspace.Remote = r.head
	receipt := nodeapi.ApplyResult{Status: r.status, Candidate: nodeapi.Commit{Root: candidate.String()}}
	if r.status == "branched" {
		stash := &r.workspace.Stashes[0]
		stash.Status, stash.Branch = "branched", "conflicts/other/candidate"
		receipt.Branch = &nodeapi.ObservedHead{Name: stash.Branch}
	} else {
		r.workspace.Stashes = nil
		if r.status == "fast_forward" {
			r.workspace.Base = r.head
			if r.head.Root != candidate.String() {
				r.workspace.Base = bucketsync.Head{Root: candidate.String(), CommitID: "mine", Revision: r.head.Revision - 1}
				receipt.Head = nodeapi.ObservedHead{Root: candidate.String(), CommitID: "mine", Revision: r.head.Revision - 1}
			}
		}
	}
	view := r.workspace
	out := bucketsync.PushOutcome{Workspace: view, Result: receipt, FetchError: r.fetchError}
	if r.fetchError == "" {
		out.Observed = &view
	}
	return out, nil
}

func TestSyncPushUsesFreshObservationOnce(t *testing.T) {
	for _, status := range []string{"fast_forward", "branched", "merged"} {
		t.Run(status, func(t *testing.T) {
			s, remote, roots, fs, path := watchFixture(t)
			s.plan.Layout = "flat-v1"
			roots.accepted = fs.root
			r := &observedPushSync{fakeSync: remote, status: status, head: bucketsync.Head{Root: fs.root.String(), CommitID: "final", Revision: 3}}
			s.sync = r
			fs.onRestore = func() { t.Fatal("identical Root must not be downloaded") }
			got, err := s.Sync(t.Context(), "change")
			if status == "branched" {
				if !errors.Is(err, ErrBackupConflict) || len(remote.workspace.Stashes) != 1 {
					t.Fatalf("conflict not retained: %v, %+v", err, remote.workspace)
				}
			} else if err != nil || got.CheckoutPending || remote.workspace.Base != r.head {
				t.Fatalf("publication failed: %+v, %v", got, err)
			}
			if slices.Contains(*fs.order, "observe") || slices.Contains(*fs.order, "pull") || len(roots.observed) != 1 || roots.observed[0].commitID != "final" {
				t.Fatalf("redundant or missed observation: %v, %+v", *fs.order, roots.observed)
			}
			assertTreeValue(t, filepath.Dir(path), "original")
		})
	}
}

func TestSyncPushFetchFailureDoesNotRetryPublication(t *testing.T) {
	s, remote, roots, fs, _ := watchFixture(t)
	roots.accepted = fs.root
	r := &observedPushSync{fakeSync: remote, status: "fast_forward", head: bucketsync.Head{Root: fs.root.String(), CommitID: "published", Revision: 1}, fetchError: "offline"}
	s.sync = r
	got, err := s.Sync(t.Context(), "")
	if err == nil || !strings.Contains(err.Error(), "offline") || got.Pending || slices.Contains(*fs.order, "observe") {
		t.Fatalf("acknowledged push: %+v, %v, %v", got, err, *fs.order)
	}
	*fs.order = nil
	if _, err := s.Sync(t.Context(), ""); err != nil || !slices.Equal(*fs.order, []string{"status", "observe"}) {
		t.Fatalf("refresh should not republish: %v, %v", err, *fs.order)
	}
}

func TestSyncPushMergeCarriesIndependentEdits(t *testing.T) {
	for _, status := range []string{"merged", "fast_forward"} {
		for _, layout := range []string{"flat-v1", "rooted-v1"} {
			t.Run(status+"/"+layout, func(t *testing.T) {
				s, remote, roots, fs, path := watchFixture(t)
				s.plan.Layout = layout
				dir := filepath.Dir(path)
				merged := cid.MustParse("bafkreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku")
				r := &observedPushSync{fakeSync: remote, status: status, head: bucketsync.Head{Root: merged.String(), CommitID: "merged", Revision: 3}}
				s.sync = r
				draft := filepath.Join(dir, "draft")
				r.onPush = func() {
					view := *fs.datasets[fs.root.String()]
					view.root = merged
					fs.datasets[merged.String()] = &view
					fs.snapshots["bind-a"] = "remote"
					writeTreeValue(t, draft, "written during push")
				}
				got, err := s.Sync(t.Context(), "")
				if !errors.Is(err, ErrUnacceptedRoot) || !got.CheckoutPending || got.Pending || remote.workspace.Base.Root == merged.String() || slices.Contains(*fs.order, "observe") {
					t.Fatalf("unaccepted server merge: %+v, %v, %v", got, err, *fs.order)
				}
				assertTreeValue(t, dir, "original")
				assertTreeValue(t, draft, "written during push")
				roots.accepted = merged
				s.ignore = &workspace.IgnoreConfig{}
				scratch := filepath.Join(dir, "draft.swp")
				if err := os.WriteFile(scratch, []byte("ignored"), 0600); err != nil {
					t.Fatal(err)
				}
				writeTreeValue(t, draft, "written after push")
				if _, err = s.Commit(t.Context(), ""); !errors.Is(err, ErrPendingWorkspace) {
					t.Fatalf("commit bypassed pending checkout: %v", err)
				}
				*fs.order = nil
				got, err = s.Sync(t.Context(), "")
				if err != nil || got.CheckoutPending || got.LocalCommit != "merged" || got.LocalRoot != merged.String() || r.workspace.Base != r.head || slices.Contains(*fs.order, "push") {
					t.Fatalf("checkout: %+v, %v, %v", got, err, *fs.order)
				}
				assertTreeValue(t, dir, "remote")
				assertTreeValue(t, draft, "written after push")
				if data, err := os.ReadFile(scratch); err != nil || string(data) != "ignored" {
					t.Fatalf("scratch: %q, %v", data, err)
				}
				state, err := s.WorkspaceStatus(t.Context())
				if err != nil || state.CheckoutPending || state.Pending || len(state.Changes) != 2 || state.Changes[1].Path != "draft/value.txt" {
					t.Fatalf("expected uncommitted edits on the new baseline: %+v, %v", state, err)
				}
			})
		}
	}
}

func TestSyncPushMergeResumesAfterCheckoutInterruption(t *testing.T) {
	s, remote, roots, fs, path := watchFixture(t)
	s.plan.Layout = "flat-v1"
	dir := filepath.Dir(path)
	merged := cid.MustParse("bafkreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku")
	r := &observedPushSync{fakeSync: remote, status: "merged", head: bucketsync.Head{Root: merged.String(), CommitID: "merged", Revision: 3}, advanceErr: errors.New("interrupted before updating history")}
	s.sync = r
	roots.accepted = merged
	r.onPush = func() {
		view := *fs.datasets[fs.root.String()]
		view.root = merged
		fs.datasets[merged.String()] = &view
		fs.snapshots["bind-a"] = "remote"
	}
	if _, err := s.Sync(t.Context(), ""); !errors.Is(err, r.advanceErr) {
		t.Fatalf("missed simulated interruption: %v", err)
	}
	assertTreeValue(t, dir, "remote")
	if last, err := s.lastBackup(); err != nil || !last.CheckoutPending || last.LocalRoot != fs.root.String() {
		t.Fatalf("lost the frozen comparison index: %+v, %v", last, err)
	}
	if state, err := s.WorkspaceStatus(t.Context()); err != nil || !state.CheckoutPending || state.LocalRoot != merged.String() || state.LocalCommit != "merged" || len(state.Changes) != 0 {
		t.Fatalf("status used the pre-install index: %+v, %v", state, err)
	}
	writeTreeValue(t, dir, "original")
	if state, err := s.WorkspaceStatus(t.Context()); err != nil || !state.CheckoutPending || len(state.Changes) != 1 || state.Changes[0].Path != "value.txt" {
		t.Fatalf("status lost an edit made after installation: %+v, %v", state, err)
	}
	draft := filepath.Join(dir, "draft")
	writeTreeValue(t, draft, "newer local")
	fs.onRestore = func() { t.Fatal("replayed a completed installation") }
	*fs.order = nil
	got, err := s.Sync(t.Context(), "")
	if err != nil || got.CheckoutPending || got.LocalCommit != "merged" || slices.Contains(*fs.order, "push") {
		t.Fatalf("resume failed: %+v, %v, %v", got, err, *fs.order)
	}
	assertTreeValue(t, dir, "original")
	assertTreeValue(t, draft, "newer local")
	if state, err := s.WorkspaceStatus(t.Context()); err != nil || state.CheckoutPending || len(state.Changes) != 3 {
		t.Fatalf("expected dirty files to stay uncommitted: %+v, %v", state, err)
	}
}

func TestSyncPushMergeRejectsConcurrentPathEdits(t *testing.T) {
	s, remote, roots, fs, path := watchFixture(t)
	s.plan.Layout = "flat-v1"
	merged := cid.MustParse("bafkreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku")
	r := &observedPushSync{fakeSync: remote, status: "merged", head: bucketsync.Head{Root: merged.String(), CommitID: "merged", Revision: 3}}
	s.sync = r
	roots.accepted = merged
	r.onPush = func() {
		view := *fs.datasets[fs.root.String()]
		view.root = merged
		fs.datasets[merged.String()] = &view
		fs.snapshots["bind-a"] = "remote"
		writeTreeValue(t, filepath.Dir(path), "newer local")
	}
	for i := 0; i < 2; i++ {
		*fs.order = nil
		got, err := s.Sync(t.Context(), "")
		if !errors.Is(err, ErrBackupConflict) || !got.CheckoutPending || got.Pending || remote.workspace.Base.Root != "" || slices.Contains(*fs.order, "push") != (i == 0) {
			t.Fatalf("unsafe conflicting checkout: %+v, %v, %v", got, err, *fs.order)
		}
		assertTreeValue(t, filepath.Dir(path), "newer local")
	}
}

func TestSyncPushMergeRejectsOrphanedChildren(t *testing.T) {
	child := filepath.Join("d", "edited")
	before := map[string]*treeNode{"d": {Kind: "dir"}, child: {Kind: "file"}}
	for _, after := range []map[string]*treeNode{{}, {"d": {Kind: "file"}}} {
		if err := preserveLocalEdits(before, after, []string{child}); !errors.Is(err, ErrBackupConflict) {
			t.Fatalf("lost a local file under a replaced directory: %v", err)
		}
	}
	after := map[string]*treeNode{"d": {Kind: "dir"}, child: {Kind: "file"}}
	if err := preserveLocalEdits(nil, after, []string{"d"}); !errors.Is(err, ErrBackupConflict) {
		t.Fatalf("lost a remote file under a locally deleted directory: %v", err)
	}
}
