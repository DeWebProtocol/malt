package application_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/application"
	"github.com/dewebprotocol/malt-client/unixfs"
	model "github.com/dewebprotocol/malt-client/unixfs/model"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/ipfs/go-cid"
)

type storeFixture struct {
	unixfs.Reader
	root  cid.Cid
	dirs  map[string][]model.DirectoryEntry
	files map[string]string
}

func (s storeFixture) Stat(_ context.Context, root cid.Cid, path string) (*unixfs.Stat, error) {
	if entries, ok := s.dirs[path]; ok && root.Equals(s.root) {
		return &unixfs.Stat{Kind: unixfs.StagedKindDirectory, Entries: entries}, nil
	}
	return nil, unixfs.ErrNotFound
}
func (s storeFixture) ReadFileRange(_ context.Context, root cid.Cid, path string, offset, length uint64) (*unixfs.ReadResult, error) {
	if v, ok := s.files[path]; ok && root.Equals(s.root) && offset == 0 && length == 65537 {
		return &unixfs.ReadResult{Body: []byte(v), TotalSize: uint64(len(v))}, nil
	}
	return nil, unixfs.ErrNotFound
}

func TestExportAppManifestCoverage(t *testing.T) {
	root := testCID(t, "selected")
	release, err := maltcid.NewRoot(maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, make([]byte, 48))
	if err != nil {
		t.Fatal(err)
	}
	s := storeFixture{root: root, dirs: map[string][]model.DirectoryEntry{
		"":           {{Name: "app.json", Type: "file"}, {Name: "data", Type: "dir"}},
		"data":       {{Name: "tasks", Type: "dir"}},
		"data/tasks": {{Name: "a.json", Type: "file"}},
	}, files: map[string]string{"app.json": `{"id":"studio.todo","version":"0.0.26","root":"` + release.String() + `"}`, "data/tasks/a.json": "null"}}
	read := func(ok bool) {
		t.Helper()
		result, err := application.ExportApp(t.Context(), s, root)
		if ok {
			if err != nil || result.Root != root.String() || string(result.Records["tasks/a.json"]) != "null" {
				t.Fatal(result, err)
			}
		} else if err == nil || result != nil {
			t.Fatal("incomplete export", result, err)
		}
	}
	read(true)
	lock := s.files["app.json"]
	for _, invalid := range []string{strings.Repeat(" ", 1024) + lock, strings.Replace(lock, release.String(), "babcdefghijklmnop", 1), strings.Replace(lock, release.String(), "release", 1), strings.Replace(lock, "0.0.26", "00.0.26", 1), strings.Replace(lock, "studio.todo", "todo", 1)} {
		s.files["app.json"] = invalid
		read(false)
	}
	s.files["app.json"] = lock
	for _, invalid := range []string{"", `{"x":0,"x":1}`, `{} []`, `"\ud800"`, strings.Repeat(" ", 65536) + "0"} {
		s.files["data/tasks/a.json"] = invalid
		read(false)
	}
	delete(s.files, "data/tasks/a.json")
	read(false)
	s.files["data/tasks/a.json"] = "null"
	s.dirs["data/tasks"] = append(s.dirs["data/tasks"], s.dirs["data/tasks"][0])
	read(false)
	s.dirs["data/tasks"] = []model.DirectoryEntry{{Name: "../a.json", Type: "file"}}
	s.files["data/tasks/../a.json"] = "null"
	read(false)
	delete(s.dirs, "data/tasks")
	read(false)
}
