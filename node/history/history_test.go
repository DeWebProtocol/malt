package history

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/badger"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
)

type fakeRoots struct {
	missing, installFail, hasBlob bool
	prepares                      int
	heads                         map[string]uint64
}

func (r *fakeRoots) HasBlob(context.Context, cid.Cid) (bool, error) { return r.hasBlob, nil }

func (r *fakeRoots) PreparePublication(context.Context, cid.Cid) error {
	r.prepares++
	if r.missing {
		return errors.New("missing materialization")
	}
	return nil
}

func (r *fakeRoots) MaterializeHead(_ context.Context, name string, revision uint64, _ cid.Cid) error {
	if r.installFail {
		return errors.New("failed to install")
	}
	if r.heads == nil {
		r.heads = make(map[string]uint64)
	}
	r.heads[name] = revision
	return nil
}

func openHistory(t *testing.T, kv kvstore.KVStore, roots *fakeRoots) *Store {
	t.Helper()
	h, err := Open(t.Context(), kv, roots, "bkt_home", "self", "flat-v1", "")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

type client struct {
	key ed25519.PrivateKey
}

func newClient(t *testing.T) client {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return client{key}
}

func (c client) sign(t *testing.T, req nodeapi.ApplyRequest) nodeapi.ApplyRequest {
	t.Helper()
	r, err := nodeapi.SignApply("bkt_home", "self", req, time.Now(), c.key)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (c client) request(t *testing.T, op string, marker byte, base nodeapi.ObservedHead) nodeapi.ApplyRequest {
	t.Helper()
	root, err := maltcid.NewRoot(maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.IPA256}, bytes.Repeat([]byte{marker}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return c.sign(t, nodeapi.ApplyRequest{
		OperationID: op, CandidateRoot: root.String(), Branch: base.Name,
		BaseCommit: base.CommitID, BaseRevision: base.Revision, BaseRoot: base.Root,
	})
}

type readCount uint64

func (n *readCount) Spend(work uint64) error {
	*n += readCount(work)
	return nil
}

func TestFetchRefsIncludesConflictsWithoutMovingMain(t *testing.T) {
	ctx := t.Context()
	db := memory.New()
	defer db.Close()
	s := openHistory(t, db, new(fakeRoots))
	remote, err := s.Branch("main")
	if err != nil {
		t.Fatal(err)
	}
	reader := remote.(nodeapi.RefReader)
	if snapshot, err := s.PushRefs(ctx, 1); err == nil || snapshot != nil {
		t.Fatal("did not enforce the snapshot budget")
	}
	start, err := reader.FetchRefs(ctx, 0)
	if err != nil || start.Revision != 1 || len(start.Branches) != 1 || start.Branches[0].Name != "main" {
		t.Fatalf("initial snapshot = %+v, %v", start, err)
	}
	c := newClient(t)
	first, err := s.Push(ctx, c.request(t, "first", 1, start.Branches[0]))
	if err != nil {
		t.Fatal(err)
	}
	before, err := reader.FetchRefs(ctx, start.Revision)
	if err != nil || before.Revision != 2 || len(before.Branches) != 1 || before.Branches[0] != first.Head {
		t.Fatalf("main snapshot = %+v, %v", before, err)
	}
	stale := c.request(t, "second", 2, start.Branches[0])
	result, err := s.Push(ctx, stale)
	if err != nil || result.Status != "branched" || result.Branch == nil {
		t.Fatalf("conflict = %+v, %v", result, err)
	}
	after, err := reader.FetchRefs(ctx, before.Revision)
	if err != nil || after.Revision != 3 || !reflect.DeepEqual(after.Branches, []nodeapi.ObservedHead{*result.Branch, first.Head}) {
		t.Fatalf("conflict snapshot = %+v, %v", after, err)
	}
	if _, err := s.Push(ctx, stale); err != nil {
		t.Fatal(err)
	}
	var reads readCount
	current, err := reader.FetchRefs(kvstore.WithReadWorkBudget(ctx, &reads), after.Revision)
	if err != nil || current.Revision != after.Revision || !current.Unchanged || current.Branches != nil || reads != 1 {
		t.Fatalf("poll after replay = %+v, reads = %d, %v", current, reads, err)
	}
	named, err := s.CreateBranch(ctx, "feature", result.Branch.CommitID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateBranch(ctx, "feature", first.Head.CommitID); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate branch = %v", err)
	}
	updated, err := s.Push(ctx, c.request(t, "edit", 3, named))
	if err != nil {
		t.Fatal(err)
	}
	s = openHistory(t, db, new(fakeRoots))
	reopened, err := s.FetchRefs(ctx, after.Revision)
	if err != nil || reopened.Revision != 5 || !reflect.DeepEqual(reopened.Branches, []nodeapi.ObservedHead{*result.Branch, updated.Head, first.Head}) {
		t.Fatalf("named branch after restart = %+v, %v", reopened, err)
	}
}

func TestConcurrentPublicationAndConflictNaming(t *testing.T) {
	ctx := t.Context()
	roots := new(fakeRoots)
	s := openHistory(t, memory.New(), roots)
	c := newClient(t)
	start, err := s.Push(ctx, c.request(t, "initial", 1, nodeapi.ObservedHead{}))
	if err != nil {
		t.Fatal(err)
	}
	left, right := c.request(t, "left", 2, start.Head), c.request(t, "right", 3, start.Head)
	var wg sync.WaitGroup
	for _, req := range []nodeapi.ApplyRequest{left, right, left, right} {
		wg.Go(func() {
			result, err := s.Push(ctx, req)
			if err != nil || nodeapi.ValidateApplyResult("bkt_home", req, result) != nil {
				t.Errorf("publish %s = %+v, %v", req.OperationID, result, err)
			}
		})
	}
	wg.Wait()
	refs, err := s.Branches(ctx)
	if err != nil || len(refs) != 2 || refs[0].Kind != "conflict" || refs[1].Name != "main" || refs[1].Revision != 2 || roots.prepares != 3 {
		t.Fatalf("refs = %+v, prepares = %d, %v", refs, roots.prepares, err)
	}
	conflict, main := refs[0], refs[1]
	if conflict.CommitID == main.CommitID || conflict.Root == main.Root {
		t.Fatal("missing competing edit")
	}
	named, err := s.CreateBranch(ctx, "feature", conflict.CommitID)
	if err != nil || named.Name != "heads/feature" || named.CommitID != conflict.CommitID || named.Root != conflict.Root {
		t.Fatalf("named = %+v, %v", named, err)
	}
	if _, err := s.CreateBranch(ctx, "feature", main.CommitID); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate branch = %v", err)
	}
	feature, err := s.Branch("feature")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := feature.ApplyCandidate(ctx, c.request(t, "wrong branch", 4, main)); err == nil {
		t.Fatal("accepted another branch's request")
	}
	result, err := feature.ApplyCandidate(ctx, c.request(t, "feature", 5, named))
	if err != nil || result.Status != "fast_forward" || result.Head.Revision != 2 {
		t.Fatalf("named branch push = %+v, %v", result, err)
	}
	if got, err := feature.ObserveHead(ctx); err != nil || *got != result.Head {
		t.Fatalf("branch head = %+v, %v", got, err)
	}
	if got, err := s.Head(ctx, ""); err != nil || got != main {
		t.Fatalf("main changed = %+v, %v", got, err)
	}
	if _, err := s.Branch(conflict.Name); err == nil {
		t.Fatal("directly selected a conflict ref for writing")
	}
	if refs, err := s.Branches(ctx); err != nil || len(refs) != 3 || refs[0] != conflict {
		t.Fatalf("conflict ref lost after naming: %+v, %v", refs, err)
	}
}

func TestPublicationGuards(t *testing.T) {
	ctx := t.Context()
	roots := new(fakeRoots)
	s := openHistory(t, memory.New(), roots)
	c := newClient(t)
	req := c.request(t, "publish", 1, nodeapi.ObservedHead{})
	unsigned := req
	unsigned.SignedCommit = nil
	altered := req
	altered.Message = "modified"
	other, err := nodeapi.SignApply("bkt_home", "someone", req, time.Now(), c.key)
	if err != nil {
		t.Fatal(err)
	}
	missing := req
	missing.ChangeSetCID = "bafkqaaa"
	for _, bad := range []nodeapi.ApplyRequest{unsigned, altered, other, c.sign(t, missing)} {
		if _, err := s.Push(ctx, bad); err == nil {
			t.Fatalf("accepted invalid request %+v", bad)
		}
	}
	roots.missing = true
	if _, err := s.Push(ctx, req); err == nil {
		t.Fatal("published an unmaterialized Root")
	}
	if h, err := s.Head(ctx, "main"); err != nil || h.Revision != 0 || roots.prepares != 1 {
		t.Fatalf("head = %+v, prepares = %d, %v", h, roots.prepares, err)
	}
	if _, err := s.GetCommit(ctx, req.SignedCommit.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unpublished commit = %v", err)
	}
	roots.missing = false
	roots.hasBlob = true
	sent := c.sign(t, missing)
	result, err := s.Push(ctx, sent)
	if err != nil {
		t.Fatal(err)
	}
	for _, changed := range []nodeapi.ApplyRequest{newClient(t).sign(t, sent), c.sign(t, altered)} {
		if _, err := s.Push(ctx, changed); !errors.Is(err, ErrConflict) {
			t.Fatalf("push ID reuse = %v", err)
		}
	}
	newSignature, err := nodeapi.SignApply("bkt_home", "self", sent, time.Now().Add(time.Hour), c.key)
	if err != nil {
		t.Fatal(err)
	}
	if retry, err := s.Push(ctx, newSignature); err != nil || !reflect.DeepEqual(result, retry) {
		t.Fatalf("re-signed retry changed receipt: %+v, %v", retry, err)
	}
	if _, err := s.Push(ctx, c.request(t, "advance", 2, result.Head)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Push(ctx, sent); err != nil || roots.heads["bkt_home/main"] != 2 {
		t.Fatalf("stale retry changed current materialization: %v, %v", roots.heads, err)
	}
}

func TestRecoverPublicationAfterInstallFailure(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	openDB := func() *badger.KV {
		kv, err := badger.New(badger.WithPath(dir), badger.WithSmallFootprint())
		if err != nil {
			t.Fatal(err)
		}
		return kv
	}
	db := openDB()
	s := openHistory(t, db, &fakeRoots{installFail: true})
	req := newClient(t).request(t, "publish", 1, nodeapi.ObservedHead{})
	if _, err := s.Push(ctx, req); err == nil {
		t.Fatal("expected installation error")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openDB()
	defer db.Close()
	roots := new(fakeRoots)
	for _, id := range [][3]string{{"other", "self", "flat-v1"}, {"bkt_home", "someone", "flat-v1"}, {"bkt_home", "self", "rooted-v1"}} {
		if _, err := Open(ctx, db, roots, id[0], id[1], id[2], ""); !errors.Is(err, ErrConflict) {
			t.Fatalf("wrong identity accepted: %v", err)
		}
	}
	reopened := openHistory(t, db, roots)
	if s.SigningInfo() != reopened.SigningInfo() || roots.heads["bkt_home/main"] != 1 {
		t.Fatal("restart did not recover the published ref and signing identity")
	}
	got, err := reopened.Push(ctx, req)
	if err != nil || got.Status != "fast_forward" || got.Head.Revision != 1 || got.Commit.ID != req.SignedCommit.ID || roots.prepares != 0 {
		t.Fatalf("restart retry = %+v, %v", got, err)
	}
}

func TestRejectUnknownLayoutAndIncompleteIdentity(t *testing.T) {
	ctx := t.Context()
	kv := memory.New()
	roots := new(fakeRoots)
	for _, layout := range []string{"", "unknown"} {
		if _, err := Open(ctx, kv, roots, "bkt_home", "self", layout, ""); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted layout %q: %v", layout, err)
		}
	}
	h, err := Open(ctx, kv, roots, "bkt_home", "self", "rooted-v1", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.CreateBranch(ctx, "feature", ""); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{refPrefix + "main", identityKey} {
		if err := kv.Delete(ctx, []byte(key)); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(ctx, kv, roots, "bkt_home", "self", "rooted-v1", ""); err == nil {
			t.Fatalf("accepted existing history without %s", key)
		}
	}
}

func TestEncryptionIsPartOfStoredBucketIdentity(t *testing.T) {
	ctx := t.Context()
	kv := memory.New()
	defer kv.Close()
	open := func(layout, encryption string) error {
		_, err := Open(ctx, kv, new(fakeRoots), "bkt_home", "self", layout, encryption)
		return err
	}
	if !errors.Is(open("rooted-v1", "e2ee"), ErrInvalid) || !errors.Is(open("flat-v1", "unknown"), ErrInvalid) {
		t.Fatal("invalid encryption format accepted")
	}
	for range 2 {
		if err := open("flat-v1", "e2ee"); err != nil {
			t.Fatal(err)
		}
	}
	if err := open("flat-v1", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("encrypted Bucket reopened as ordinary UnixFS: %v", err)
	}
	batch := kv.Batch()
	defer batch.Cancel()
	if err := put(batch, identityKey, identity{Bucket: "bkt_home", Owner: "self", Layout: "flat-v1"}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := open("flat-v1", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing encryption marker silently defaulted to plaintext: %v", err)
	}
}
