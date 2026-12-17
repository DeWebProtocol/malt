//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package durablefile

import "os"

// SyncParent is a no-op where directory fsync is unavailable.
func SyncParent(string) error { return nil }

// SyncDirectory is a no-op where directory fsync is unavailable.
func SyncDirectory(*os.File) error { return nil }
