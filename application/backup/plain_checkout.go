package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dewebprotocol/malt-client/unixfs"
	model "github.com/dewebprotocol/malt-client/unixfs/model"
	"github.com/dewebprotocol/malt-client/workspace"
	cid "github.com/ipfs/go-cid"
)

// The server merged the published snapshot, not any edits made afterwards.
// Compare the frozen index with both the live tree and the verified incoming
// tree. Keep the incoming index intact so later local edits remain dirty.
func (s *PlanService) planMergedCheckout(ctx context.Context, base, incoming workspace.Index, entries []installTransactionEntry) error {
	if !s.plan.Plain() || len(entries) != 1 || len(s.plan.Bindings) != 1 {
		return fmt.Errorf("server merge requires a single UnixFS workspace")
	}
	id := s.plan.Bindings[0].ID
	if base[id] == nil || incoming[id] == nil {
		return fmt.Errorf("missing workspace index for server merge")
	}
	view, err := s.inspect(ctx, base)
	if err != nil {
		return err
	}
	fingerprints, local, err := s.scan(ctx, view)
	if err != nil {
		return err
	}
	if err := s.recheckSelection(ctx, base, view); err != nil {
		return err
	}
	entries[0].ExpectedFingerprint = fingerprints[id]
	remoteChanges := make(map[string]bool)
	for _, change := range base.Diff(incoming, true) {
		remoteChanges[change.Path] = true
	}
	for _, change := range base.Diff(local, true) {
		if remoteChanges[change.Path] {
			a, aOK := local[id][change.Path]
			b, bOK := incoming[id][change.Path]
			if aOK != bOK || a.Mode.Type() != b.Mode.Type() || a.CID != b.CID || a.Size != b.Size {
				return fmt.Errorf("%w: edits after push overlap the server merge at %q, preserve the local edits and compare with a separate restore", ErrBackupConflict, change.Path)
			}
			continue
		}
		entries[0].keepLocal = append(entries[0].keepLocal, filepath.FromSlash(change.Path))
	}
	return nil
}

// Retained paths stay in place. Reject a directory deletion or type change
// on one side that would drop a changed descendant on the other.
func preserveLocalEdits(before, after map[string]*treeNode, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	for _, path := range paths {
		if node := before[path]; node != nil {
			after[path] = node
		} else {
			delete(after, path)
		}
	}
	for path := range after {
		parent := filepath.Dir(path)
		if parent != "." && (after[parent] == nil || after[parent].Kind != "dir") {
			return fmt.Errorf("%w: server merge and local edits disagree about directory %q", ErrBackupConflict, parent)
		}
	}
	return nil
}

// Only sync may consult the live workspace. Restores, historical archives
// and manual merge inputs have no implicit dependency on a local directory.
func (f *plainPlanFilesystem) restoreWorkspace(ctx context.Context, dataset *PlanDataset, target *os.Root, previous workspace.Tree) error {
	source, _, err := openPinnedSource(f.plan.Bindings[0].Source)
	if err != nil {
		return f.RestoreBindingRoot(ctx, dataset, f.binding.ID, target, nil)
	}
	defer source.Close()
	reader, err := unixfs.NewReader(unixfs.ReaderOptions{
		Layout: f.layout.Kind(), Remote: f.remote, Blocks: newWorkspaceBlocks(source, previous, f.blocks),
	})
	if err != nil {
		return err
	}
	return archiveDirectory(ctx, reader, dataset.root, "", target)
}

type workspaceBlock struct {
	path   string
	offset int64
	size   int64
}

type workspaceBlocks struct {
	source    *os.Root
	locations map[string]workspaceBlock
	fallback  unixfs.BlockGetter
}

func newWorkspaceBlocks(source *os.Root, previous workspace.Tree, fallback unixfs.BlockGetter) *workspaceBlocks {
	locations := make(map[string]workspaceBlock, len(previous))
	for name, entry := range previous {
		name = filepath.FromSlash(name)
		if !entry.Mode.IsRegular() || !filepath.IsLocal(name) || entry.Size < 0 {
			continue
		}
		if entry.Size <= model.DefaultChunkSize {
			locations[entry.CID] = workspaceBlock{path: name, size: entry.Size}
			continue
		}
		for i, key := range entry.Chunks {
			offset := int64(i) * model.DefaultChunkSize
			if offset >= entry.Size {
				break
			}
			locations[key] = workspaceBlock{path: name, offset: offset, size: min(entry.Size-offset, model.DefaultChunkSize)}
		}
	}
	return &workspaceBlocks{source, locations, fallback}
}

// A path is only a hint. The requested CID comes from the verifying reader.
// Late saves, stale locations or missing files always fall through to CAS.
func (b *workspaceBlocks) Get(ctx context.Context, key cid.Cid) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if entry, ok := b.locations[key.String()]; ok && key.Type() == cid.Raw {
		if body, ok := b.read(entry, key); ok {
			return body, nil
		}
	}
	return b.fallback.Get(ctx, key)
}

func (b *workspaceBlocks) read(entry workspaceBlock, key cid.Cid) ([]byte, bool) {
	info, err := b.source.Lstat(entry.path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < entry.offset+entry.size {
		return nil, false
	}
	file, err := b.source.Open(entry.path)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) {
		return nil, false
	}
	body := make([]byte, entry.size)
	if _, err = file.ReadAt(body, entry.offset); err != nil {
		return nil, false
	}
	actual, err := key.Prefix().Sum(body)
	return body, err == nil && actual.Equals(key)
}
