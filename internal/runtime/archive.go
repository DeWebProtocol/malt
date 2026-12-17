package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/transport"
	"github.com/dewebprotocol/malt-client/unixfs"
	cid "github.com/ipfs/go-cid"
)

// ArchiveUnixFS pins one selected branch Head before traversing the immutable
// tree. Branch metadata alone cannot authorize substituting another Root.
func (s *Services) ArchiveUnixFS(ctx context.Context, cfg *config.Config, binding backup.Plan, root cid.Cid, directory string) (_ string, resultErr error) {
	if !binding.Plain() {
		return "", fmt.Errorf("ordinary UnixFS archive requires a plain Bucket")
	}
	opts, err := RequiredGatewayOptions(cfg, binding.BucketID, binding.Branch)
	if err != nil {
		return "", err
	}
	remote, err := transport.New(opts)
	if err != nil {
		return "", err
	}
	head, err := remote.BucketHead(ctx)
	if err != nil {
		return "", err
	}
	if !root.Defined() || head.Root != root.String() {
		return "", fmt.Errorf("archive Root differs from the selected Bucket branch Head")
	}
	layout, err := DatasetLayout(ctx, remote, binding.Layout)
	if err != nil {
		return "", err
	}
	store, err := s.PlanStore(cfg)
	if err != nil {
		return "", err
	}
	plans, err := store.List()
	if err != nil {
		return "", err
	}
	protected := s.ProtectedPaths(cfg)
	for _, plan := range plans {
		for _, binding := range plan.Bindings {
			protected = append(protected, binding.Source)
		}
	}
	blocks, err := ComposeCAS(cfg, remote, true)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, blocks.Close()) }()
	reader, err := unixfs.NewReader(unixfs.ReaderOptions{Remote: remote, Blocks: blocks, Layout: layout})
	if err != nil {
		return "", err
	}
	return backup.ArchiveUnixFS(ctx, reader, root, directory, protected)
}
