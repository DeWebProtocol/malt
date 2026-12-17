package backup

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
)

// ArchiveTo restores a caller-selected encrypted snapshot into a separate
// plaintext directory. Historical snapshots carry their own authenticated
// binding names. Neither a newer Head nor the current binding list can
// substitute different data for the requested Root.
func (s *PlanService) ArchiveTo(ctx context.Context, directory string, root cid.Cid) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	protected := append(append([]string(nil), s.protected...), s.restoreProtected...)
	return archiveAt(ctx, directory, root, protected, s.plan.Bindings, func(destination *os.Root) error {
		dataset, err := s.loadDataset(ctx, root)
		if err != nil {
			return fmt.Errorf("load encrypted snapshot: %w", err)
		}
		if dataset == nil || !dataset.root.Equals(root) || dataset.manifest.DatasetID != s.plan.BucketID {
			return fmt.Errorf("archive does not match the selected Bucket and Root")
		}
		manifest := planManifestFromDataset(dataset.manifest)
		if len(s.plan.Bindings) != 0 && s.plan.ID != manifest.PlanID {
			return fmt.Errorf("archive belongs to a different plan")
		}
		if err := validateDiscoveredPlanManifest(manifest, s.plan.Branch); err != nil {
			return err
		}
		return s.restoreBindings(ctx, dataset, manifest, destination)
	})
}

// Archive writes are append-only. Populate a fresh tree under a pinned parent,
// then publish it with a single rename. The caller's live directories and the
// restore/sync journals are never installation targets.
func archiveAt(ctx context.Context, directory string, root cid.Cid, protected []string, bindings []Binding, populate func(*os.Root) error) (_ string, resultErr error) {
	descriptor, _, err := maltcid.ParseRoot(root)
	if err != nil || descriptor.Layout != maltcid.Map {
		return "", fmt.Errorf("archive requires a MALT Map Root")
	}
	if directory == "" {
		return "", fmt.Errorf("archive directory is required")
	}
	directory, err = filepath.Abs(directory)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	name := root.String()
	destination := filepath.Join(directory, name)
	if err := validateRestoreDestination(destination, protected, bindings); err != nil {
		return "", err
	}
	if err := mkdirAllDurable(directory, 0o700); err != nil {
		return "", err
	}
	parent, _, err := openPinnedSource(directory)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, parent.Close()) }()
	existing := func() (bool, error) {
		info, err := parent.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return false, fmt.Errorf("archive destination is not a real directory: %s", destination)
		}
		return true, nil
	}
	// Avoid even temporary plaintext files if the final path is unsafe.
	if _, err := existing(); err != nil {
		return "", err
	}
	staging := ".malt-archive-" + rand.Text()
	if err := parent.Mkdir(staging, 0o700); err != nil {
		return "", err
	}
	staged, err := parent.Lstat(staging)
	if err != nil {
		return "", err
	}
	if !staged.IsDir() || staged.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("archive staging directory changed")
	}
	verifyStaging := func() error {
		info, err := parent.Lstat(staging)
		if err != nil {
			return err
		}
		if !os.SameFile(staged, info) {
			return fmt.Errorf("archive staging directory changed")
		}
		return nil
	}
	published := false
	defer func() {
		if !published && verifyStaging() == nil {
			resultErr = errors.Join(resultErr, parent.RemoveAll(staging))
		}
	}()
	next, err := parent.OpenRoot(staging)
	if err != nil {
		return "", err
	}
	if info, err := next.Stat("."); err != nil || !os.SameFile(staged, info) {
		return "", errors.Join(fmt.Errorf("cannot pin archive staging directory"), err, next.Close())
	}
	if err := populate(next); err != nil {
		return "", errors.Join(err, next.Close())
	}
	if err := errors.Join(ctx.Err(), syncRoot(next), next.Close(), verifyStaging()); err != nil {
		return "", err
	}
	exists, err := existing()
	if err != nil {
		return "", err
	}
	if exists {
		// A directory with a matching name could be incomplete or modified.
		// Require the actual local contents to match a fresh verified restore.
		actual, err := plaintextContentFingerprintRoot(ctx, parent, name)
		if err != nil {
			return "", err
		}
		want, err := plaintextContentFingerprintRoot(ctx, parent, staging)
		if err != nil {
			return "", err
		}
		if actual != want {
			return "", fmt.Errorf("existing archive differs from verified contents: %s", destination)
		}
		return destination, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := parent.Rename(staging, name); err != nil {
		return "", err
	}
	published = true
	return destination, syncRoot(parent)
}
