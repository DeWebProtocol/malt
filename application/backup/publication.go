package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/internal/durablefile"
	cid "github.com/ipfs/go-cid"
)

type frozenPublisher interface {
	PublishFrozen(context.Context, string, cid.Cid) error
}
type stashSigner interface {
	PrepareCommit(context.Context, cid.Cid, bucketsync.Head, string, bucketsync.CommitOptions) (bucketsync.Stash, error)
	SignStash(context.Context, bucketsync.Stash, bool) (bucketsync.Stash, error)
}

func (s *PlanService) prepareCommit(ctx context.Context, candidate cid.Cid, base bucketsync.Head, message string, mode backupMode) (bucketsync.Stash, error) {
	signer, ok := s.sync.(stashSigner)
	if !ok {
		return bucketsync.Stash{}, fmt.Errorf("workspace lacks a local commit signer")
	}
	profile := s.Policy()
	opts := bucketsync.CommitOptions{
		LocalOnly:     mode == localCommit || mode == scheduledCommit && profile.Offline == "freeze",
		FreezeOffline: profile.Offline == "freeze",
	}
	if profile.Merge == "preserve" {
		opts.MergePolicy = "preserve"
	}
	return signer.PrepareCommit(ctx, candidate, base, message, opts)
}

// This directory is private to a plan. Temporary snapshot recovery must
// never erase an outstanding commit while offline.
func (s *PlanService) commitDirectory() string {
	return filepath.Join(s.lockPath+".outbox", "commit")
}

func (s *PlanService) freeze(ctx context.Context, snapshot PlanFilesystemSnapshot) error {
	local, ok := snapshot.(interface {
		Freeze(context.Context, string) error
	})
	if !ok {
		return fmt.Errorf("filesystem cannot freeze a local snapshot")
	}
	if err := s.cleanPublication(); err != nil {
		return err
	}
	parent := filepath.Dir(s.commitDirectory())
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	if err := durablefile.SyncParent(parent); err != nil {
		return err
	}
	return local.Freeze(ctx, s.commitDirectory())
}

// Call only under the operation lease and only when there is no pending
// journal. This also reclaims a crash between freezing and journaling.
func (s *PlanService) cleanPublication() error {
	directory := filepath.Dir(s.commitDirectory())
	if err := os.RemoveAll(directory); err != nil {
		return err
	}
	return durablefile.SyncParent(directory)
}
