package backup

import (
	"context"
	"os"
	"path/filepath"

	"github.com/dewebprotocol/malt-client/unixfs"
	model "github.com/dewebprotocol/malt-client/unixfs/model"
	"github.com/dewebprotocol/malt-client/workspace"
	cid "github.com/ipfs/go-cid"
)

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
