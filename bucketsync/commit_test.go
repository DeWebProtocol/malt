package bucketsync

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/nodeapi"
	cid "github.com/ipfs/go-cid"
)

type signingGateway struct {
	fakeGateway
	key                 ed25519.PrivateKey
	author              string
	lookupErr           error
	lookups, signatures int
}

func (g *signingGateway) SigningAuthor(context.Context) (string, error) {
	g.lookups++
	return g.author, g.lookupErr
}

func (g *signingGateway) PrepareLocalCommit(_ context.Context, r nodeapi.ApplyRequest, author string) (*nodeapi.Commit, error) {
	g.signatures++
	signed, err := nodeapi.SignApply("bkt_one", author, r, time.Now(), g.key)
	return signed.SignedCommit, err
}

func signingFixture(t *testing.T) (*Service, *signingGateway, Stash) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	g := &signingGateway{key: key, author: "alice"}
	g.head = testHead("cmt_base", testCID(t, "base"), 1, time.Now().UTC())
	s, err := OpenRemote(filepath.Join(t.TempDir(), "ws.json"), g, "bkt_one")
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.Pull(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	stash, err := s.Stage(testCID(t, "candidate"), w.Base, cid.Undef, "update")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.withState(true, func() error {
		current := s.workspace()
		current.SigningAuthor = "alice"
		s.state.Workspaces[s.stateKey] = current
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return s, g, stash
}

func TestSignStashRefreshesAccountBeforeFirstOnlineSignature(t *testing.T) {
	s, g, stash := signingFixture(t)
	g.author = "bob"
	signed, err := s.SignStash(t.Context(), stash, false)
	if err != nil || signed.SignedCommit == nil || signed.SignedCommit.Author != "bob" || g.lookups != 1 || g.signatures != 1 {
		t.Fatalf("fresh signature %+v, err=%v", signed, err)
	}
	w, err := s.Status()
	if err != nil || w.SigningAuthor != "bob" {
		t.Fatalf("cache %q, err=%v", w.SigningAuthor, err)
	}
	g.author = "alice"
	if _, err := s.SignStash(t.Context(), stash, false); err == nil || g.signatures != 1 {
		t.Fatal("stale unsigned caller re-signed or published a pending commit for another author")
	}
	g.author = "bob"
	retry, err := s.SignStash(t.Context(), stash, false)
	if err != nil || retry.SignedCommit.ID != signed.SignedCommit.ID || g.signatures != 1 || g.lookups != 3 {
		t.Fatalf("failed to reuse original signature: %+v, %v", retry, err)
	}
}

func TestSignStashPreservesOfflineCommitButStopsPublication(t *testing.T) {
	for _, localOnly := range []bool{true, false} {
		s, g, stash := signingFixture(t)
		g.lookupErr = &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("offline")}
		signed, err := s.SignStash(t.Context(), stash, localOnly)
		if localOnly && (err != nil || g.lookups != 0) || !localOnly && (!errors.Is(err, g.lookupErr) || g.lookups != 1) {
			t.Fatalf("local=%v err=%v lookups=%d", localOnly, err, g.lookups)
		}
		if signed.SignedCommit == nil || signed.SignedCommit.Author != "alice" || !signed.RequestFrozen {
			t.Fatal("offline signature missing")
		}
		reopened, err := OpenRemote(s.path, g, "bkt_one")
		if err != nil {
			t.Fatal(err)
		}
		g.lookupErr = nil
		g.author = "bob"
		if _, err := reopened.SignStash(t.Context(), stash, false); err == nil {
			t.Fatal("allowed upload under changed account")
		}
		g.author = "alice"
		retry, err := reopened.SignStash(t.Context(), stash, false)
		if err != nil || retry.SignedCommit.ID != signed.SignedCommit.ID || g.signatures != 1 {
			t.Fatalf("offline commit changed after restart: %v", err)
		}
	}
}

func TestSignStashDoesNotFallbackOnAccountRejection(t *testing.T) {
	s, g, stash := signingFixture(t)
	g.lookupErr = errors.New("unauthorized")
	if _, err := s.SignStash(t.Context(), stash, false); !errors.Is(err, g.lookupErr) || g.signatures != 0 {
		t.Fatalf("used cached author despite rejection: %v", err)
	}
}
