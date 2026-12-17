//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package fs

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

type posixRootLock struct {
	file *os.File
}

func acquireRootLock(root *os.Root) (rootLock, error) {
	file, err := root.OpenFile(rootLockFile, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("filesystem KV root is already open: %w", err)
	}
	if err := validateRootLockFile(root, file); err != nil {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
		_ = file.Close()
		return nil, err
	}
	return &posixRootLock{file: file}, nil
}

func (l *posixRootLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	err := errors.Join(unix.Flock(int(l.file.Fd()), unix.LOCK_UN), l.file.Close())
	l.file = nil
	return err
}
