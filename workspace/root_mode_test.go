package workspace

import (
	"os"
	"testing"
)

func TestBindingDirectoryModeIsLocal(t *testing.T) {
	a := Tree{"": {Mode: os.ModeDir | 0700}, "sub": {Mode: os.ModeDir | 0700}}
	b := Tree{"": {Mode: os.ModeDir | 0755}, "sub": {Mode: os.ModeDir | 0700}}
	if !a.Equal(b, false) || len(Index{"d": a}.Diff(Index{"d": b}, false)) != 0 {
		t.Fatal("binding root mode triggered a commit")
	}
	b["sub"] = Entry{Mode: os.ModeDir | 0755}
	if a.Equal(b, false) || len(Index{"d": a}.Diff(Index{"d": b}, false)) != 1 {
		t.Fatal("nested E2EE directory mode change not detected")
	}
	if !a.Equal(b, true) || len(Index{"d": a}.Diff(Index{"d": b}, true)) != 0 {
		t.Fatal("ordinary directory mode triggered a commit")
	}
}
