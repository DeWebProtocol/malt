package writeplan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dewebprotocol/malt-core/protocol"
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

func TestFreezeExactRetryAfterRestart(t *testing.T) {
	ctx := t.Context()
	p := fixture(t)
	p.Base = cid.Undef
	body := []byte("first")
	key, err := (cid.Prefix{Version: 1, Codec: cid.Raw, MhType: mh.SHA2_256, MhLength: -1}).Sum(body)
	if err != nil {
		t.Fatal(err)
	}
	p.Blocks = []Block{{CID: key, Read: func(context.Context) ([]byte, error) { return body, nil }}}
	directory := filepath.Join(t.TempDir(), "pending")
	if err := Freeze(ctx, directory, p); err != nil {
		t.Fatal(err)
	}
	if err := Freeze(ctx, directory, p); !errors.Is(err, os.ErrExist) {
		t.Fatalf("replaced frozen plan: %v", err)
	}
	body[0] = '!'
	p.Candidates[0].State.Entries[0].Label[0] = '!'
	restored, err := Thaw(directory)
	if err != nil {
		t.Fatal(err)
	}
	if restored.TransactionID != p.TransactionID || restored.Base.Defined() || !restored.Root.Equals(p.Root) {
		t.Fatal("retry identity changed")
	}
	uploads := 0
	blocks := blockFunc(func(ctx context.Context, data []byte, codec uint64) (cid.Cid, error) {
		uploads++
		if string(data) != "first" || codec != cid.Raw {
			t.Fatal("retry lost original block")
		}
		return key, nil
	})
	graph := candidateFunc(func(_ context.Context, c protocol.AuthenticationCandidate) (cid.Cid, error) {
		uploads++
		if string(c.State.Entries[0].Label) != "name" {
			t.Fatal("retry lost original candidate")
		}
		return restored.Root, nil
	})
	if err := restored.Persist(ctx, blocks, graph); err != nil || uploads != 2 {
		t.Fatalf("retry: %v; %d calls", err, uploads)
	}
	if err := os.WriteFile(filepath.Join(directory, key.String()), body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := restored.Persist(ctx, blocks, graph); err == nil || uploads != 2 {
		t.Fatalf("corrupt retry: %v; %d calls", err, uploads)
	}
	if err := os.WriteFile(filepath.Join(directory, "plan.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Thaw(directory); err == nil {
		t.Fatal("corrupt metadata accepted")
	}
}

func TestFreezeInterruptedOrInvalidPlanNotPublished(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p := fixture(t)
	dir := t.TempDir()
	directory := filepath.Join(dir, "pending")
	if err := Freeze(ctx, directory, p); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	p.Blocks = []Block{Bytes(cid.MustParse("bafkqaaa"), []byte("wrong"))}
	if err := Freeze(t.Context(), directory, p); err == nil {
		t.Fatal("accepted wrong payload")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("partially visible publication: %v %v", entries, err)
	}
}
