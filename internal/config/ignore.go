package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dewebprotocol/malt-client/internal/durablefile"
	"github.com/dewebprotocol/malt-client/internal/securefile"
	"github.com/dewebprotocol/malt-client/workspace"
)

// InstallIgnoreDefaults creates an editable, owner-private copy. Only an
// explicitly confirmed reset may replace an existing file.
func InstallIgnoreDefaults(path string, reset bool) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("workspace ignore rules need an absolute path")
	}
	if existing, err := os.Lstat(path); err == nil {
		if !existing.Mode().IsRegular() {
			return fmt.Errorf("global ignore path %q must be a regular file", path)
		}
		if !reset {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	out, err := os.CreateTemp(filepath.Dir(path), ".ignore-*")
	if err != nil {
		return err
	}
	name := out.Name()
	defer os.Remove(name)
	if err = securefile.Secure(name); err == nil {
		_, err = out.WriteString(workspace.DefaultIgnoreRules)
	}
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	if reset {
		err = os.Rename(name, path)
	} else {
		// Link a fully written file without ever replacing an existing
		// user edit or exposing a partially written list to the daemon.
		err = os.Link(name, path)
	}
	if err != nil {
		return fmt.Errorf("install global ignore file %q: %w", path, err)
	}
	return durablefile.SyncParent(path)
}
