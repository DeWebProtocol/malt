package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/unixfs"
	encryptedfs "github.com/dewebprotocol/malt-client/unixfs/encrypted"
	model "github.com/dewebprotocol/malt-client/unixfs/model"
	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
)

func TestArchiveEncryptedRetainsHistoricalBindingsWithoutTouchingWorkspace(t *testing.T) {
	// Deliberately provide no syncer, trust store or history. An archive
	// operation reads one exact Root without advancing any of them.
	var calls []string
	fs := newInspectingPlanFilesystem(&calls)
	s := PlanService{
		plan: Plan{ID: "plan_a", Name: "Notes", BucketID: "bkt_a", Branch: "main",
			Bindings: []Binding{{ID: "a", Name: "New name", PathName: "new", Source: t.TempDir()}}},
		keys: fixedKeys{epoch: 1}, filesystem: fs,
	}
	manifest := encryptedfs.DatasetManifest{
		DatasetID: "bkt_a", DatasetName: "Notes", PlanID: "plan_a", Branch: "main",
		Bindings: []encryptedfs.BindingManifest{{ID: "a", Name: "Old name", PathName: "old"}},
	}
	first := fs.root
	fs.datasets[first.String()] = &PlanDataset{root: first, manifest: manifest}
	fs.snapshots["a"] = "original"
	parent := t.TempDir()
	for range 2 {
		dst, err := s.ArchiveTo(t.Context(), parent, first)
		if err != nil || dst != filepath.Join(parent, first.String()) {
			t.Fatalf("archive path %q: %v", dst, err)
		}
	}
	descriptor, commitment, err := maltcid.ParseRoot(first)
	if err != nil {
		t.Fatal(err)
	}
	commitment[0]++
	second, err := maltcid.NewRoot(descriptor, commitment)
	if err != nil {
		t.Fatal(err)
	}
	fs.datasets[second.String()] = &PlanDataset{root: second, manifest: manifest}
	fs.snapshots["a"] = "replacement"
	if _, err := s.ArchiveTo(t.Context(), parent, second); err != nil {
		t.Fatal(err)
	}
	delete(fs.datasets, first.String())
	if _, err := s.ArchiveTo(t.Context(), parent, first); err == nil {
		t.Fatal("accepted a missing remote snapshot")
	}
	for root, expected := range map[cid.Cid]string{first: "original", second: "replacement"} {
		b, err := os.ReadFile(filepath.Join(parent, root.String(), "old", "value.txt"))
		if err != nil || string(b) != expected {
			t.Fatalf("archive %s: %q, %v", root, b, err)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("unexpected backup operations %v", calls)
	}
	fs.datasets[second.String()].manifest.Branch = "other"
	if _, err := s.ArchiveTo(t.Context(), parent, second); err == nil {
		t.Fatal("accepted mismatched branch")
	}
	if _, err := s.ArchiveTo(t.Context(), s.plan.Bindings[0].Source, second); err == nil || !strings.Contains(err.Error(), "overlaps binding") {
		t.Fatalf("allowed archive in live binding: %v", err)
	}
}

type archiveReader struct {
	unixfs.Reader
	root   cid.Cid
	faulty bool
	child  string
}

func (r archiveReader) Stat(_ context.Context, root cid.Cid, name string) (*unixfs.Stat, error) {
	if !root.Equals(r.root) {
		return nil, errors.New("unexpected root")
	}
	switch name {
	case "":
		return &unixfs.Stat{Kind: unixfs.StagedKindDirectory, Entries: []model.DirectoryEntry{{Name: "docs", Type: model.DirectoryEntryTypeDir}}}, nil
	case "docs":
		return &unixfs.Stat{Kind: unixfs.StagedKindDirectory, Entries: []model.DirectoryEntry{{Name: r.child, Type: model.DirectoryEntryTypeFile}}}, nil
	}
	return nil, errors.New("unexpected directory")
}

func (r archiveReader) ReadFileRange(_ context.Context, root cid.Cid, name string, off, length uint64) (*unixfs.ReadResult, error) {
	if !r.root.Equals(root) || name != "docs/notes" || length == 0 {
		return nil, errors.New("unexpected range")
	}
	data := []byte("abcdef")
	stop := min(off+3, uint64(len(data)))
	if r.faulty && off > 0 {
		stop = off
	}
	return &unixfs.ReadResult{Offset: off, End: stop, TotalSize: uint64(len(data)), Body: data[off:stop]}, nil
}

func TestArchiveUnixFSVerifiesRangesAndPreservesExisting(t *testing.T) {
	root := newInspectingPlanFilesystem(nil).root
	reader := archiveReader{root: root, child: "notes"}
	parent := t.TempDir()
	save := func() error { _, err := ArchiveUnixFS(t.Context(), reader, root, parent, nil); return err }
	reader.faulty = true
	if err := save(); err == nil {
		t.Fatal("accepted stalled range")
	}
	reader.faulty = false
	reader.child = "../../outside"
	if err := save(); err == nil {
		t.Fatal("accepted an unsafe directory entry")
	}
	reader.child = "notes"
	if _, err := ArchiveUnixFS(t.Context(), reader, root, parent, []string{parent}); err == nil {
		t.Fatal("allowed archive in protected directory")
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected output after failed attempts: %v %v", entries, err)
	}
	if err := save(); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(parent, root.String(), "docs", "notes")
	if b, err := os.ReadFile(name); err != nil || string(b) != "abcdef" {
		t.Fatalf("archived file: %q,%v", b, err)
	}
	if err := os.WriteFile(name, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := save(); err == nil {
		t.Fatal("accepted locally altered archive")
	}
	if b, err := os.ReadFile(name); err != nil || string(b) != "changed" {
		t.Fatalf("overwrote existing archive: %q,%v", b, err)
	}
}

func TestArchiveRejectsSymlinkDestination(t *testing.T) {
	root := newInspectingPlanFilesystem(nil).root
	parent, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(parent, root.String())); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	reader := archiveReader{root: root, child: "notes"}
	if _, err := ArchiveUnixFS(t.Context(), reader, root, parent, nil); err == nil {
		t.Fatal("accepted a symlink archive")
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("wrote outside archive: %v %v", entries, err)
	}
}

func TestArchiveCancelledBeforePublishAndRefusesExistingFile(t *testing.T) {
	root := newInspectingPlanFilesystem(nil).root
	parent := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := archiveAt(ctx, parent, root, nil, nil, func(temp *os.Root) error {
		if err := temp.WriteFile("partial", []byte("private"), 0o600); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatalf("partial archive after cancellation: %v %v", entries, err)
	}
	name := filepath.Join(parent, root.String())
	if err := os.WriteFile(name, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = archiveAt(t.Context(), parent, root, nil, nil, func(*os.Root) error {
		t.Fatal("attempted restore despite destination collision")
		return nil
	})
	if err == nil {
		t.Fatal("accepted file collision")
	}
	if data, err := os.ReadFile(name); err != nil || string(data) != "keep" {
		t.Fatalf("altered file: %q %v", data, err)
	}
}
