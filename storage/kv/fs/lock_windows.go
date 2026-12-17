//go:build windows

package fs

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

type windowsRootLock struct {
	file       *os.File
	overlapped windows.Overlapped
}

func acquireRootLock(root *os.Root) (rootLock, error) {
	file, err := root.OpenFile(rootLockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	lock := &windowsRootLock{file: file}
	err = windows.LockFileEx(
		windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&lock.overlapped,
	)
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("filesystem KV root is already open: %w", err)
	}
	if err := validateRootLockFile(root, file); err != nil {
		_ = windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &lock.overlapped)
		_ = file.Close()
		return nil, err
	}
	return lock, nil
}

func (l *windowsRootLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	err := errors.Join(
		windows.UnlockFileEx(windows.Handle(l.file.Fd()), 0, 1, 0, &l.overlapped),
		l.file.Close(),
	)
	l.file = nil
	return err
}
