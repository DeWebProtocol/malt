//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package fs_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dewebprotocol/malt-client/storage/kv/fs"
	"golang.org/x/sys/unix"
)

func TestFSKVIgnoresUnindexedFIFO(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "ab")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(directory, "cd"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := fs.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if has, err := store.Has(t.Context(), []byte{0xab, 0xcd}); err != nil || has {
		t.Fatalf("unindexed FIFO exposed as a value: has=%v err=%v", has, err)
	}
}
