package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestIndexRetainsOnlyInstalledSnapshot(t *testing.T) {
	dir := t.TempDir()
	old, err := (Index{}).Save(dir)
	if err != nil {
		t.Fatal(err)
	}
	current, err := (Index{"docs": Tree{}}).Save(dir)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "keep")
	if err := os.WriteFile(other, []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := RetainCurrent(dir, current); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, current); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("index not reclaimed: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal(err)
	}
	if err := RetainCurrent(dir, old); err == nil {
		t.Fatal("prune without an installed index")
	}
	if _, err := Load(dir, current); err != nil {
		t.Fatal(err)
	}
}
