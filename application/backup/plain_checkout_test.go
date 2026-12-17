package backup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	model "github.com/dewebprotocol/malt-client/unixfs/model"
	cid "github.com/ipfs/go-cid"
)

type countedFallback struct{ calls int }

func (c *countedFallback) Get(_ context.Context, key cid.Cid) ([]byte, error) {
	c.calls++
	return nil, fmt.Errorf("remote payload unavailable: %s", key)
}

func TestPlainCheckoutVerifiesWorkspaceBlocks(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	small := []byte("original")
	large := bytes.Repeat([]byte{42}, model.DefaultChunkSize+3)
	for path, body := range map[string][]byte{"small": small, "large": large} {
		if err := os.WriteFile(filepath.Join(dir, path), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	_, tree, err := indexTree(ctx, root, "binding", true)
	if err != nil {
		t.Fatal(err)
	}
	chunks := tree["large"].Chunks
	if len(chunks) != 2 {
		t.Fatalf("indexed blocks: %v", chunks)
	}
	remote := &countedFallback{}
	blocks := newWorkspaceBlocks(root, tree, remote)
	get := func(key string, want []byte) {
		t.Helper()
		body, err := blocks.Get(ctx, cid.MustParse(key))
		if err != nil || !bytes.Equal(body, want) {
			t.Fatalf("local block %s: %v", key, err)
		}
	}
	get(tree["small"].CID, small)
	get(chunks[0], large[:model.DefaultChunkSize])
	get(chunks[1], large[model.DefaultChunkSize:])
	if remote.calls != 0 {
		t.Fatal("unchanged payloads downloaded")
	}
	large[0]++
	if err = os.WriteFile(filepath.Join(dir, "large"), large, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(dir, "small")); err != nil {
		t.Fatal(err)
	}
	get(chunks[1], large[model.DefaultChunkSize:])
	for _, key := range []string{tree["small"].CID, chunks[0]} {
		if _, err = blocks.Get(ctx, cid.MustParse(key)); err == nil {
			t.Fatal("stale local payload accepted")
		}
	}
	if remote.calls != 2 {
		t.Fatalf("remote calls=%d, want two missing or changed blocks", remote.calls)
	}
}
