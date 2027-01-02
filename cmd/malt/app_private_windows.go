package main

import (
	"os"

	"github.com/dewebprotocol/malt-client/internal/securefile"
	"golang.org/x/sys/windows"
)

func privateAppFile(f *os.File, info os.FileInfo) bool {
	h := windows.Handle(f.Fd())
	if info.IsDir() {
		ok, err := securefile.IsCurrentOwnerHandle(h)
		return err == nil && ok
	}
	ok, err := securefile.IsSecureHandle(h)
	return err == nil && ok
}
