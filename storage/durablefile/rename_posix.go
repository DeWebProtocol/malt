//go:build !windows

// Package durablefile publishes synced files by same-directory rename.
package durablefile

import (
	"errors"
	"os"
)

func Rename(from, to string) error { return os.Rename(from, to) }
func SyncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
