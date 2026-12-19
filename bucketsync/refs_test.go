package bucketsync

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dewebprotocol/malt-client/nodeapi"
	cid "github.com/ipfs/go-cid"
)

type refsRemote struct {
	capabilityRemote
	scope string
	fetch func(uint64) (*nodeapi.RefSnapshot, error)
}

func (r *refsRemote) RefScope() string {
	if r.scope == "" {
		return "test"
	}
	return r.scope
}

func (r *refsRemote) FetchRefs(_ context.Context, since uint64) (*nodeapi.RefSnapshot, error) {
	return r.fetch(since)
}

func TestPostPushRejectsIncompleteConflictRefresh(t *testing.T) {
	ctx := t.Context()
	main := nodeapi.ObservedHead{DatasetID: "docs", Name: "main", Kind: "main", State: "open", Revision: 1, CommitID: "other", Root: testCID(t, "other").String()}
	branch := nodeapi.ObservedHead{DatasetID: "docs", Name: "conflicts/me/one", Kind: "conflict", State: "open", Revision: 1, CommitID: "mine", Root: testCID(t, "mine").String()}
	r := &refsRemote{}
	r.binding = nodeapi.DatasetBinding{DatasetID: "docs", Branch: "main"}
	r.fetch = func(since uint64) (*nodeapi.RefSnapshot, error) {
		return &nodeapi.RefSnapshot{DefaultBranch: "main", Revision: since + 2, Branches: []nodeapi.ObservedHead{main}}, nil
	}
	s, err := OpenRemote(filepath.Join(t.TempDir(), "state.json"), r, "docs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Observe(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.fetchRefs(ctx, r, false, &nodeapi.ApplyResult{Head: main, Branch: &branch, Status: "branched"})
	if err == nil {
		t.Fatalf("accepted missing conflict: %+v", got)
	}
	w, err := s.Status()
	if err != nil || w.Refs.Revision != 2 {
		t.Fatalf("overwrote valid cursor: %+v %v", w, err)
	}
}

func TestPostPushSnapshotPreservesBaseAndSkipsOnlyCoveredReads(t *testing.T) {
	for _, mode := range []string{"same", "newer", "incomplete", "missing", "wrong-bucket", "conflicting"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			r := &refsRemote{}
			r.binding = nodeapi.DatasetBinding{DatasetID: "docs", Branch: "main"}
			head := nodeapi.ObservedHead{DatasetID: "docs", Name: "main", Kind: "main", State: "open"}
			fetches := 0
			r.fetch = func(since uint64) (*nodeapi.RefSnapshot, error) {
				fetches++
				if fetches > 1 && (since != 1 || r.calls != 1) {
					t.Fatal("preflight read or wrong cursor")
				}
				return &nodeapi.RefSnapshot{DefaultBranch: "main", Revision: head.Revision + 1, Branches: []nodeapi.ObservedHead{head}}, nil
			}
			r.apply = func(req nodeapi.ApplyRequest) nodeapi.ApplyResult {
				commit := nodeapi.Commit{ID: "c1", DatasetID: "docs", Root: req.CandidateRoot}
				head.CommitID, head.Root, head.Revision = commit.ID, commit.Root, 1
				result := nodeapi.ApplyResult{Status: "fast_forward", Head: head, Commit: commit, Candidate: commit}
				observed := head
				switch mode {
				case "newer":
					observed.CommitID, observed.Root, observed.Revision = "c2", testCID(t, "later").String(), 2
				case "missing":
					return result
				case "incomplete":
					observed.Name, observed.Kind = "heads/dev", "explicit"
				case "wrong-bucket":
					observed.DatasetID = "other"
				case "conflicting":
					observed.CommitID = "different"
				}
				result.BucketHead = &nodeapi.RefSnapshot{DefaultBranch: "main", Revision: observed.Revision + 1, Branches: []nodeapi.ObservedHead{observed}}
				return result
			}
			s, err := OpenRemote(filepath.Join(t.TempDir(), "refs.json"), r, "docs")
			if err != nil {
				t.Fatal(err)
			}
			view, err := s.Pull(ctx)
			if err != nil {
				t.Fatal(err)
			}
			root := testCID(t, "candidate")
			if _, err := s.Stage(root, view.Base, cid.Undef, ""); err != nil {
				t.Fatal(err)
			}
			out, err := s.Push(ctx, root, cid.Undef, "")
			if err != nil || out.Observed == nil || out.Workspace.Base.CommitID != "c1" || out.FetchError != "" || len(out.Workspace.Stashes) != 0 || r.calls != 1 {
				t.Fatalf("push result %+v, %v", out, err)
			}
			wantFetches, wantRemote := 2, "c1"
			if mode == "same" || mode == "newer" {
				wantFetches = 1
			}
			if mode == "newer" {
				wantRemote = "c2"
			}
			if fetches != wantFetches || out.Observed.Remote.CommitID != wantRemote || out.Result.Head.CommitID != "c1" {
				t.Fatalf("fetches %d, outcome %+v", fetches, out)
			}
		})
	}
}

func TestRefCursorIsScopedToGateway(t *testing.T) {
	path := filepath.Join(t.TempDir(), "refs.json")
	for _, scope := range []string{"A", "B"} {
		r := &refsRemote{scope: scope}
		r.binding = nodeapi.DatasetBinding{DatasetID: "docs", Branch: "main"}
		r.fetch = func(since uint64) (*nodeapi.RefSnapshot, error) {
			if since != 0 {
				t.Fatalf("inherited another Gateway's cursor %d", since)
			}
			head := nodeapi.ObservedHead{DatasetID: "docs", Name: "main", Kind: "main", State: "open", CommitID: scope, Root: testCID(t, scope).String(), Revision: 1}
			return &nodeapi.RefSnapshot{DefaultBranch: "main", Revision: 2, Branches: []nodeapi.ObservedHead{head}}, nil
		}
		service, err := OpenRemote(path, r, "docs")
		if err != nil {
			t.Fatal(err)
		}
		view, err := service.Observe(t.Context())
		if err != nil || view.Remote.CommitID != scope || view.Refs.Revision != 2 {
			t.Fatalf("wrong snapshot on %s: %+v %v", scope, view, err)
		}
	}
}

func TestRefFetchAfterCommittedPushCanFailIndependently(t *testing.T) {
	ctx := t.Context()
	r := &refsRemote{}
	r.binding = nodeapi.DatasetBinding{DatasetID: "docs", Branch: "main"}
	head := nodeapi.ObservedHead{DatasetID: "docs", Name: "main", Kind: "main", State: "open"}
	var cursors []uint64
	r.fetch = func(since uint64) (*nodeapi.RefSnapshot, error) {
		cursors = append(cursors, since)
		switch len(cursors) {
		case 2:
			return nil, errors.New("offline")
		default:
			return &nodeapi.RefSnapshot{DefaultBranch: "main", Revision: head.Revision + 1, Branches: []nodeapi.ObservedHead{head}}, nil
		}
	}
	r.apply = func(req nodeapi.ApplyRequest) nodeapi.ApplyResult {
		commit := nodeapi.Commit{ID: "winner", DatasetID: "docs", Root: req.CandidateRoot, Message: req.Message}
		head.CommitID, head.Root, head.Revision = commit.ID, commit.Root, 1
		return nodeapi.ApplyResult{Status: "fast_forward", Head: head, Commit: commit, Candidate: commit}
	}
	path := filepath.Join(t.TempDir(), "refs.json")
	s, err := OpenRemote(path, r, "docs")
	if err != nil {
		t.Fatal(err)
	}
	view, err := s.Pull(ctx)
	if err != nil {
		t.Fatal(err)
	}
	root := testCID(t, "new")
	if _, err = s.Stage(root, view.Base, cid.Undef, "first"); err != nil {
		t.Fatal(err)
	}
	out, err := s.Push(ctx, root, cid.Undef, "first")
	if err != nil || out.FetchError == "" || out.Result.Status != "fast_forward" {
		t.Fatalf("lost receipt: %+v %v", out, err)
	}
	s, err = OpenRemote(path, r, "docs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Push(ctx, root, cid.Undef, "first"); !errors.Is(err, ErrNotStaged) {
		t.Fatalf("replayed write: %v", err)
	}
	view, err = s.Observe(ctx)
	if err != nil || len(view.Stashes) != 0 || view.Refs.Revision != 2 || view.Base != view.Remote || view.Remote.Root != root.String() || r.calls != 1 || !slices.Equal(cursors, []uint64{0, 1, 1}) {
		t.Fatalf("refresh after restart: %+v, %v, cursors %v calls %d", view, err, cursors, r.calls)
	}
}

func TestConcurrentRefFetchKeepsNewestSnapshotAndSelectedBranch(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "refs.json")
	main := nodeapi.ObservedHead{DatasetID: "docs", Name: "main", Kind: "main", State: "open"}
	topic := nodeapi.ObservedHead{DatasetID: "docs", Name: "heads/topic", Kind: "explicit", State: "open", CommitID: "T", Root: testCID(t, "T").String(), Revision: 1}
	open := func(fetch func(uint64) (*nodeapi.RefSnapshot, error)) *Service {
		r := &refsRemote{fetch: fetch}
		r.binding = nodeapi.DatasetBinding{DatasetID: "docs", Branch: "topic"}
		s, err := OpenRemoteBranch(path, r, "docs", "topic")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	newer := open(func(uint64) (*nodeapi.RefSnapshot, error) {
		return &nodeapi.RefSnapshot{DefaultBranch: "main", Revision: 5, Branches: []nodeapi.ObservedHead{main, topic}}, nil
	})
	older := open(func(uint64) (*nodeapi.RefSnapshot, error) {
		if _, err := newer.Observe(ctx); err != nil {
			t.Fatal(err)
		}
		stale := topic
		stale.CommitID, stale.Root, stale.Revision = "", "", 0
		return &nodeapi.RefSnapshot{DefaultBranch: "main", Revision: 4, Branches: []nodeapi.ObservedHead{main, stale}}, nil
	})
	view, err := older.Observe(ctx)
	if err != nil || view.Refs.Revision != 5 || view.Remote.CommitID != "T" || view.Base != (Head{}) {
		t.Fatalf("regressed: %+v %v", view, err)
	}
	missing := open(func(uint64) (*nodeapi.RefSnapshot, error) {
		return &nodeapi.RefSnapshot{DefaultBranch: "main", Revision: 6, Branches: []nodeapi.ObservedHead{main}}, nil
	})
	if _, err := missing.Observe(ctx); err == nil {
		t.Fatal("missing selected branch silently reverted to main")
	}
	got, err := newer.Status()
	if err != nil || got.Refs.Revision != 5 || got.Remote != view.Remote {
		t.Fatalf("corrupt cache: %+v %v", got, err)
	}
}
