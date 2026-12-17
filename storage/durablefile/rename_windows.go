package durablefile

import "golang.org/x/sys/windows"

// Write-through moves are the durability boundary on Windows, where directory
// handles do not support fsync.
func Rename(from, to string) error {
	source, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	target, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(source, target, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func SyncDir(string) error { return nil }
