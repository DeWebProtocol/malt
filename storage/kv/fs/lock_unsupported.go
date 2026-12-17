//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package fs

import (
	"fmt"
	"os"
	"runtime"
)

func acquireRootLock(*os.Root) (rootLock, error) {
	return nil, fmt.Errorf("filesystem KV locking is unsupported on %s", runtime.GOOS)
}
