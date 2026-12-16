package runtime

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/dewebprotocol/malt-client/internal/durablefile"
	"github.com/dewebprotocol/malt-client/internal/filelock"
	"github.com/dewebprotocol/malt-client/internal/securefile"
	"github.com/dewebprotocol/malt-client/nodeapi"
)

// API tokens authenticate the caller, never derive a signing key from them.
// Serialize the first use by CLI and daemon and publish only a complete file.
func openInstallationSigner(path string) (nodeapi.CommitSigner, error) {
	unlock, err := filelock.Acquire(path+".lock", 10*time.Second)
	if err != nil {
		return nil, err
	}
	defer unlock()
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			return nil, err
		}
		defer clear(key)
		if err := saveInstallationKey(path, key); err != nil {
			return nil, err
		}
		return nodeapi.NewEd25519CommitSigner(key)
	}
	if err != nil {
		return nil, err
	}
	// Never silently rotate a malformed, replaced or unreadable key.
	if !info.Mode().IsRegular() || info.Size() != ed25519.PrivateKeySize || (runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
		return nil, fmt.Errorf("expected an owner-only Ed25519 signing key at %q", path)
	}
	if runtime.GOOS == "windows" {
		if err := securefile.Secure(path); err != nil {
			return nil, err
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("installation signing key changed while opening")
	}
	key, err := io.ReadAll(io.LimitReader(f, ed25519.PrivateKeySize+1))
	defer clear(key)
	if err != nil {
		return nil, err
	}
	return nodeapi.NewEd25519CommitSigner(key)
}

func saveInstallationKey(path string, key ed25519.PrivateKey) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".commit-key-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = securefile.Secure(name); err == nil {
		_, err = f.Write(key)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(name, path); err != nil {
		return err
	}
	return durablefile.SyncParent(path)
}
