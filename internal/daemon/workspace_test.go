package daemon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/localapi"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/policy"
	"github.com/dewebprotocol/malt-client/trust"
	"github.com/dewebprotocol/malt-client/workspace"
)

type workspaceRecorder struct {
	calls                  []string
	head                   bucketsync.Head
	profile                policy.Profile
	opens, closes, fetches int
}

func (s *workspaceRecorder) Close() error           { s.closes++; return nil }
func (s *workspaceRecorder) Policy() policy.Profile { return s.profile }
func (s *workspaceRecorder) WorkspaceStatus(context.Context) (backup.WorkspaceStatus, error) {
	s.calls = append(s.calls, "status")
	return backup.WorkspaceStatus{BucketID: "books", Branch: "main", Base: s.head, Policy: s.profile, ConflictVersion: "reviewed",
		Changes:         []workspace.Change{{Binding: "docs", Path: "notes.txt", Status: "modified"}},
		RemoteConflicts: []string{"conflicts/bob/B"}}, nil
}

func (s *workspaceRecorder) Fetch(context.Context) (backup.FetchResult, error) {
	s.calls = append(s.calls, "fetch")
	s.fetches++
	main := nodeapi.ObservedHead{DatasetID: "books", Name: "main", Kind: "main", State: "open", CommitID: s.head.CommitID, Root: s.head.Root, Revision: s.head.Revision}
	refs := &nodeapi.RefSnapshot{Revision: 5, DefaultBranch: "main", Branches: []nodeapi.ObservedHead{main}}
	if s.fetches >= 3 {
		refs.Revision++
		branch := main
		branch.Name, branch.Kind = "heads/photos", "explicit"
		refs.Branches = append(refs.Branches, branch)
	}
	return backup.FetchResult{Head: s.head, Refs: refs}, nil
}
func (s *workspaceRecorder) record(action string) (*backup.Result, error) {
	s.calls = append(s.calls, action)
	return &backup.Result{PlanID: "local", Branch: "main", LocalRoot: s.head.Root, Source: "private-source", IndexID: "private-index"}, nil
}
func (s *workspaceRecorder) Commit(_ context.Context, msg string) (*backup.Result, error) {
	return s.record("commit " + msg)
}
func (s *workspaceRecorder) Push(context.Context) (*backup.Result, error) {
	result, _ := s.record("push")
	result.Push.Result.Status = "branched"
	result.Push.Result.Branch = &nodeapi.ObservedHead{Name: "conflicts/me/C"}
	return result, backup.ErrBackupConflict
}
func (s *workspaceRecorder) Pull(context.Context) (*backup.Result, error) { return s.record("pull") }
func (s *workspaceRecorder) Checkout(_ context.Context, head bucketsync.Head) (*backup.Result, error) {
	if head != s.head {
		return nil, backup.ErrBackupConflict
	}
	return s.record("checkout")
}
func (s *workspaceRecorder) Merge(_ context.Context, expected, msg string) (*backup.Result, error) {
	if expected != "reviewed" {
		return nil, backup.ErrBackupConflict
	}
	return s.record("merge " + msg)
}
func (s *workspaceRecorder) ResolveConflict(_ context.Context, expected string, choice backup.ConflictResolution, msg string) (*backup.Result, error) {
	if expected != "reviewed" {
		return nil, backup.ErrBackupConflict
	}
	return s.record("resolve " + string(choice) + " " + msg)
}
func (s *workspaceRecorder) CreateBranch(_ context.Context, name, id string) (nodeapi.ObservedHead, error) {
	if !s.profile.CanPublish() {
		return nodeapi.ObservedHead{}, policy.ErrForbidden
	}
	s.calls = append(s.calls, "branch "+name+" "+id)
	return nodeapi.ObservedHead{DatasetID: "books", Name: "heads/" + name, Kind: "explicit", State: "open", CommitID: id, Root: s.head.Root, Revision: 1}, nil
}

type directDaemon struct{ http.Handler }

func (d directDaemon) Do(r *http.Request) (*http.Response, error) {
	response := httptest.NewRecorder()
	d.ServeHTTP(response, r)
	return response.Result(), nil
}

func workspaceFixture(t *testing.T) (*workspaceRecorder, http.Handler, *localapi.Workspace) {
	t.Helper()
	store, err := trust.Open(filepath.Join(t.TempDir(), "roots.json"))
	if err != nil {
		t.Fatal(err)
	}
	profile, err := (policy.Catalog{}).Resolve(policy.GitLike, policy.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := &workspaceRecorder{head: bucketsync.Head{CommitID: "one", Root: "bafkqaaa", Revision: 3}, profile: profile}
	server, err := NewWithOptions(store, Options{OpenWorkspace: func(plan string) (Workspace, error) {
		s.opens++
		if plan != "my books" {
			t.Fatalf("wrong plan %q", plan)
		}
		return s, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	client, err := localapi.New(localapi.Options{HTTPClient: directDaemon{server.Handler()}})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := client.Workspace("my books")
	if err != nil {
		t.Fatal(err)
	}
	return s, server.Handler(), ws
}

func TestWorkspacePrivateAPI(t *testing.T) {
	s, _, ws := workspaceFixture(t)
	ctx := t.Context()
	p, err := ws.Policy(ctx)
	if err != nil || p != s.profile {
		t.Fatalf("policy=%+v err=%v", p, err)
	}
	st, err := ws.Status(ctx)
	if err != nil || st.Base != s.head || st.Policy != p || len(st.RemoteConflicts) != 1 {
		t.Fatalf("status=%+v err=%v", st, err)
	}
	changes, err := ws.Diff(ctx)
	if err != nil || !slices.Equal(changes, st.Changes) {
		t.Fatalf("changes=%+v err=%v", changes, err)
	}
	head, err := ws.Fetch(ctx)
	if err != nil || head.Head != s.head {
		t.Fatal(head, err)
	}
	refs, err := ws.Branches(ctx)
	if err != nil || refs.Revision != 5 {
		t.Fatal(refs, err)
	}
	if _, err = ws.Commit(ctx, "local"); err != nil {
		t.Fatal(err)
	}
	push, err := ws.Push(ctx)
	var failure *localapi.Error
	if !errors.As(err, &failure) || failure.StatusCode != http.StatusConflict || push == nil || push.Push.Result.Branch == nil || push.Push.Result.Branch.Name != "conflicts/me/C" {
		t.Fatalf("lost acknowledgement: %+v, %v", push, err)
	}
	if strings.Contains(string(failure.Result), "private-") {
		t.Fatal("workspace published private plan history")
	}
	if _, err = ws.Pull(ctx); err != nil {
		t.Fatal(err)
	}
	stale := head.Head
	stale.Revision--
	if _, err = ws.Checkout(ctx, stale); !errors.As(err, &failure) || failure.StatusCode != http.StatusConflict {
		t.Fatalf("stale checkout: %v", err)
	}
	if _, err = ws.Checkout(ctx, head.Head); err != nil {
		t.Fatal(err)
	}
	if _, err = ws.Merge(ctx, "stale", "merge"); !errors.As(err, &failure) || failure.StatusCode != http.StatusConflict {
		t.Fatalf("stale merge: %v", err)
	}
	if _, err = ws.Resolve(ctx, "stale", localapi.KeepRemote, "resolve"); !errors.As(err, &failure) || failure.StatusCode != http.StatusConflict {
		t.Fatalf("stale resolution: %v", err)
	}
	if _, err = ws.Merge(ctx, st.ConflictVersion, "merge"); err != nil {
		t.Fatal(err)
	}
	if _, err = ws.Resolve(ctx, st.ConflictVersion, localapi.Manual, "ok"); err != nil {
		t.Fatal(err)
	}
	ref, err := ws.CreateBranch(ctx, "photos", "one")
	if err != nil || ref.Name != "heads/photos" {
		t.Fatalf("ref=%+v err=%v", ref, err)
	}
	want := []string{"status", "status", "fetch", "fetch", "commit local", "push", "pull", "checkout", "merge merge", "resolve manual ok", "branch photos one"}
	if !slices.Equal(s.calls, want) || s.opens != s.closes {
		t.Fatalf("operations=%v resources=%d/%d", s.calls, s.opens, s.closes)
	}
}

func TestWorkspacePolicyRefusalIsForbidden(t *testing.T) {
	s, _, ws := workspaceFixture(t)
	p, err := (policy.Catalog{}).Resolve(policy.Mirror, policy.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s.profile = p
	_, err = ws.CreateBranch(t.Context(), "photos", s.head.CommitID)
	var failure *localapi.Error
	if !errors.As(err, &failure) || failure.StatusCode != http.StatusForbidden || len(s.calls) != 0 || s.closes != 1 {
		t.Fatalf("denied branch creation returned %v with %v and %d closes", err, s.calls, s.closes)
	}
}

func TestWorkspaceWatchIncludesChangesOutsideTheSelectedBranch(t *testing.T) {
	s, _, ws := workspaceFixture(t)
	done := errors.New("finished")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var revisions []uint64
	err := ws.Watch(ctx, time.Millisecond, func(view localapi.FetchResult) error {
		if view.Head != s.head {
			t.Fatal(view)
		}
		revisions = append(revisions, view.Refs.Revision)
		if len(view.Refs.Branches) > 1 {
			return done
		}
		return nil
	})
	if !errors.Is(err, done) || !slices.Equal(revisions, []uint64{5, 6}) || s.fetches != 3 || s.closes != 3 {
		t.Fatalf("observed %v fetches=%d closes=%d err=%v", revisions, s.fetches, s.closes, err)
	}
	cancel()
	if err = ws.Watch(ctx, time.Second, func(localapi.FetchResult) error { return nil }); !errors.Is(err, context.Canceled) || s.fetches != 3 {
		t.Fatal(err, s.fetches)
	}
}

func TestWorkspaceRequestsCannotSelectLocalPathsOrImplicitResolution(t *testing.T) {
	s, h, ws := workspaceFixture(t)
	if _, err := ws.Resolve(t.Context(), "reviewed", "", ""); err == nil {
		t.Fatal("accepted empty choice")
	}
	if _, err := ws.Merge(t.Context(), "", ""); err == nil {
		t.Fatal("accepted merge without a version")
	}
	if _, err := ws.Resolve(t.Context(), "", localapi.KeepRemote, ""); err == nil {
		t.Fatal("accepted resolution without a version")
	}
	for _, test := range []struct{ op, body string }{
		{"push", `{"bucket_id":"other"}`}, {"pull", `{"destination":"tmp"}`}, {"push", "null"},
		{"merge", `{"message":"missing version"}`}, {"resolve", `{"resolution":"keep-remote"}`},
		{"resolve", `{"expected_conflict":"reviewed"}`}, {"resolve", `{"expected_conflict":"reviewed","resolution":"keep-local","resolution":"keep-remote"}`},
		{"checkout", `{"commit_id":"one","root":"bafkqaaa"}`}, {"branch", `{"name":"photos"}`},
		{"branch", `{"name":"main","from_commit":"one"}`}, {"commit", `{"message":"ok"} {}`},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/workspaces/my%20books/"+test.op, strings.NewReader(test.body))
		response := httptest.NewRecorder()
		h.ServeHTTP(response, req)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s %s => %d", test.op, test.body, response.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/workspaces/my%20books/commit", http.NoBody)
	response := httptest.NewRecorder()
	h.ServeHTTP(response, req)
	if response.Code != http.StatusMethodNotAllowed || s.opens != 0 {
		t.Fatalf("method=%d opens=%d", response.Code, s.opens)
	}

}
