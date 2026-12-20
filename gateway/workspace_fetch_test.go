package gateway_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/dewebprotocol/malt-client/application/backup"
	cid "github.com/ipfs/go-cid"
)

// A third device can discover a competing submission even after it has
// already fetched the winning main head. Fetch cannot rebase its own edits.
func TestWorkspaceFetchDiscoversConflictWithoutMainAdvance(t *testing.T) {
	ctx := t.Context()
	winner := initialDevice(t, "flat-v1", "")
	peer := winner.clone(t)
	observer := winner.clone(t)
	observer.write(t, "unsaved.txt", "in progress")
	before, err := observer.svc.WorkspaceStatus(ctx)
	requireOK(t, err)
	winner.write(t, "value.txt", "A")
	main, err := winner.svc.Backup(ctx, "winner")
	requireOK(t, err)
	view, err := observer.svc.Fetch(ctx)
	requireOK(t, err)
	if view.Refs == nil || view.Root != main.LocalRoot || len(view.Refs.Branches) != 1 {
		t.Fatalf("missing main snapshot: %+v", view)
	}
	peer.write(t, "value.txt", "B")
	result, err := peer.svc.Backup(ctx, "competing change")
	if !errors.Is(err, backup.ErrBackupConflict) || result == nil || result.Push.Result.Branch == nil {
		t.Fatalf("expected preserved conflict, got %+v, %v", result, err)
	}
	branch := result.Push.Result.Branch.Name
	if result.Push.FetchError != "" || !slices.Equal(result.Push.Workspace.RemoteConflicts(), []string{branch}) {
		t.Fatalf("push did not refresh conflicts: %+v", result.Push)
	}
	next, err := observer.svc.Fetch(ctx)
	requireOK(t, err)
	if next.Head != view.Head || next.Refs.Revision != view.Refs.Revision+1 || len(next.Refs.Branches) != 2 {
		t.Fatalf("conflict did not independently advance refs: %+v", next)
	}
	observer.open(t)
	observer.link.offline.Store(true)
	after, err := observer.svc.WorkspaceStatus(ctx)
	requireOK(t, err)
	if after.Base != before.Base || after.Accepted != before.Accepted || after.Remote != view.Head ||
		after.Pending || len(after.Conflicts) != 0 || !slices.Equal(after.RemoteConflicts, []string{branch}) {
		t.Fatalf("unexpected local state after reopening: %+v", after)
	}
	expectFile(t, observer.plan.Bindings[0].Source, "unsaved.txt", "in progress")
	expectFile(t, observer.plan.Bindings[0].Source, "value.txt", "first")
	observer.link.offline.Store(false)
	cached, err := observer.svc.Fetch(ctx)
	requireOK(t, err)
	if cached.Refs.Unchanged || cached.Refs.Revision != next.Refs.Revision || len(cached.Refs.Branches) != 2 {
		t.Fatal("a conditional hit discarded the cached refs")
	}

	// The winning device also discovers the ref during a normal watch tick.
	_, err = winner.roots.AcceptCandidate(winner.alias(), cid.MustParse(main.LocalRoot), "test")
	requireOK(t, err)
	_, err = winner.svc.SyncWithOptions(ctx, "", backup.SyncOptions{Watch: true})
	requireOK(t, err)
	conflicts, err := winner.svc.ConflictStatus()
	requireOK(t, err)
	if len(conflicts.Stashes) != 0 || !slices.Equal(conflicts.RemoteConflicts, []string{branch}) {
		t.Fatalf("missing remote-only conflict on watch: %+v", conflicts)
	}
}
