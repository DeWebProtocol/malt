package fs

import (
	"fmt"
	"os"
)

const rootLockFile = ".LOCK"

type rootLock interface {
	Close() error
}

func validateRootLockFile(root *os.Root, file *os.File) error {
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	current, err := root.Lstat(rootLockFile)
	if err != nil {
		return err
	}
	if current.Mode()&os.ModeSymlink != 0 || !current.Mode().IsRegular() || !opened.Mode().IsRegular() || !os.SameFile(current, opened) {
		return fmt.Errorf("filesystem KV lock path %q must identify the opened regular file", rootLockFile)
	}
	return nil
}
