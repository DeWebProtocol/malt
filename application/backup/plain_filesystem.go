package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/unixfs"
	encryptedfs "github.com/dewebprotocol/malt-client/unixfs/encrypted"
	model "github.com/dewebprotocol/malt-client/unixfs/model"
	"github.com/dewebprotocol/malt-client/writeplan"
	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
)

// A plain Bucket has one UnixFS root and no backup metadata on the server.
// One local directory projects to that entire root, including top-level files.
// Plan identity, binding names and the branch-only restore folder are local.
type plainPlanFilesystem struct {
	plan    Plan
	binding encryptedfs.BindingManifest
	layout  unixfs.Layout
	graph   nodeapi.AuthenticationWriter
	remote  unixfs.Remote
	reader  unixfs.Reader
	blocks  unixfs.BlockStore
	profile PlanFilesystemProfile
}

// NewPlainPlanFilesystem is selected only for explicit, unencrypted UnixFS
// Bucket metadata. An unavailable key on an encrypted Bucket must never select it.
func NewPlainPlanFilesystem(plan Plan, kind unixfs.LayoutKind, graph nodeapi.AuthenticationWriter, remote unixfs.Remote, blocks unixfs.BlockStore, profile PlanFilesystemProfile) (PlanFilesystem, error) {
	if !plan.Plain() || plan.Layout != string(kind) || graph == nil || profile == nil {
		return nil, fmt.Errorf("plain UnixFS requires matching Bucket metadata and publication capabilities")
	}
	if err := validatePlan(plan); err != nil {
		return nil, err
	}
	layout, err := unixfs.NewLayout(kind)
	if err != nil {
		return nil, err
	}
	binding := encryptedfs.BindingManifest{ID: "workspace", Name: "workspace", PathName: "workspace"}
	switch len(plan.Bindings) {
	case 0: // Reconstruct a local mapping for a branch-only restore.
	case 1:
		b := plan.Bindings[0]
		binding = encryptedfs.BindingManifest{ID: b.ID, Name: b.Name, PathName: b.PathName}
	default:
		return nil, fmt.Errorf("a plain UnixFS Bucket binds exactly one workspace directory")
	}
	reader, err := unixfs.NewReader(unixfs.ReaderOptions{Layout: kind, Remote: remote, Blocks: blocks})
	if err != nil {
		return nil, err
	}
	return &plainPlanFilesystem{plan: clonePlan(plan), binding: binding, layout: layout, graph: graph, remote: remote, reader: reader, blocks: blocks, profile: profile}, nil
}

func (f *plainPlanFilesystem) UnixFSLayout() string { return string(f.layout.Kind()) }

func (f *plainPlanFilesystem) DefaultBackend(ctx context.Context) (maltcid.BackendKind, error) {
	return f.profile.DefaultBackend(ctx)
}

func (f *plainPlanFilesystem) LoadDataset(ctx context.Context, root cid.Cid, datasetID, branch string, _ encryptedfs.KeyResolver) (*PlanDataset, error) {
	if !root.Defined() || datasetID != f.plan.BucketID || branch != f.plan.Branch {
		return nil, fmt.Errorf("plain UnixFS root or Bucket selection mismatch")
	}
	top, err := f.reader.Stat(ctx, root, "")
	if err != nil {
		return nil, err
	}
	if top == nil || top.Kind != unixfs.StagedKindDirectory {
		return nil, fmt.Errorf("plain Bucket root must be a UnixFS directory")
	}
	// This descriptor is strictly in-memory. No reserved filenames, metadata
	// blocks or encryption conventions are imposed on other UnixFS clients.
	manifest := encryptedfs.DatasetManifest{DatasetID: datasetID, PlanID: f.plan.ID, DatasetName: f.plan.Name, Branch: branch, Bindings: []encryptedfs.BindingManifest{f.binding}}
	return &PlanDataset{plain: f, root: root, manifest: manifest, bindings: []encryptedfs.BindingView{{Manifest: f.binding, Root: root}}}, nil
}

func (f *plainPlanFilesystem) RestoreBinding(ctx context.Context, d *PlanDataset, id, destination string, keys encryptedfs.KeyResolver) error {
	if err := os.MkdirAll(destination, 0700); err != nil {
		return err
	}
	root, _, err := openPinnedSource(destination)
	if err != nil {
		return err
	}
	return errors.Join(f.RestoreBindingRoot(ctx, d, id, root, keys), root.Close())
}

func (f *plainPlanFilesystem) RestoreBindingRoot(ctx context.Context, d *PlanDataset, id string, root *os.Root, _ encryptedfs.KeyResolver) error {
	if d == nil || d.plain != f || id != f.binding.ID || root == nil {
		return fmt.Errorf("plain UnixFS restore requires the selected verified workspace")
	}
	return archiveDirectory(ctx, f.reader, d.root, "", root)
}

func (f *plainPlanFilesystem) RecoverSnapshots(ctx context.Context, directory string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return recoverSnapshotDirectory(directory)
}

func (f *plainPlanFilesystem) PublishFrozen(ctx context.Context, directory string, expected cid.Cid) error {
	return publishFrozen(ctx, directory, expected, f.blocks, f.graph)
}

type plainPlanSnapshot struct {
	filesystem *plainPlanFilesystem
	staging    *writeplan.Staging
	writer     *unixfs.AuthenticationAdapter
	candidate  cid.Cid
	plan       *writeplan.Plan
}

func (f *plainPlanFilesystem) BeginSnapshot(ctx context.Context, backend maltcid.BackendKind, directory string) (PlanFilesystemSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var profile maltcid.ProfileID
	switch backend {
	case maltcid.BackendKindKZG:
		profile = maltcid.KZG4096
	case maltcid.BackendKindIPA:
		profile = maltcid.IPA256
	default:
		return nil, fmt.Errorf("unsupported plain UnixFS commitment backend %q", backend)
	}
	if filepath.Clean(directory) == "." || len(f.plan.Bindings) != 1 {
		return nil, fmt.Errorf("plain UnixFS snapshot requires a staging directory and one bound workspace")
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, err
	}
	// Both read-through ports are deliberately absent. Snapshot preparation
	// must finish while offline and publication may retry after a restart.
	staging, err := writeplan.NewStaging(directory, nil, nil)
	if err != nil {
		return nil, err
	}
	writer, err := unixfs.NewAuthenticationAdapter(f.layout.Kind(), staging, nil, profile)
	if err != nil {
		return nil, errors.Join(err, staging.Close())
	}
	return &plainPlanSnapshot{filesystem: f, staging: staging, writer: writer}, nil
}

func (s *plainPlanSnapshot) PrepareBinding(ctx context.Context, r encryptedfs.BindingSource) (encryptedfs.PreparedBinding, error) {
	var out encryptedfs.PreparedBinding
	f := s.filesystem
	if s.candidate.Defined() || r.Root == nil || r.Epoch != 0 || r.DatasetID != f.plan.BucketID || r.Branch != f.plan.Branch || r.BindingID != f.binding.ID || r.PathName != f.binding.PathName || r.BindingName != f.binding.Name || r.Source != f.plan.Bindings[0].Source {
		return out, fmt.Errorf("plain snapshot requires the exact selected workspace")
	}
	tree := unixfs.NewStagedDirectory()
	fingerprint, err := visitSelection(ctx, r.Root, filepath.Base(r.Source), r.Include, func(relative string, info os.FileInfo, body io.Reader) error {
		path := filepath.ToSlash(relative)
		if _, err := unixfs.ParseCanonicalStagedPath(path); err != nil {
			return err
		}
		switch {
		case info.IsDir():
			unixfs.EnsureStagedDirectory(tree, path)
			out.Directories++
			return nil
		case info.Mode().IsRegular():
			target, _, err := unixfs.MaterializeStagedFilePayload(ctx, s.staging, s.writer, body, info.Size(), model.DefaultChunkSize)
			if err != nil {
				return fmt.Errorf("materialize %q: %w", path, err)
			}
			out.Files++
			return unixfs.SetStagedFile(tree, path, target)
		default:
			return fmt.Errorf("plain UnixFS cannot represent symlinks or special files: %q", path)
		}
	})
	if err != nil {
		return out, err
	}
	result, err := f.layout.Materialize(ctx, s.writer, s.staging, tree)
	if err != nil {
		return out, err
	}
	s.candidate = result.Key
	out.Manifest = f.binding
	out.Root = s.candidate
	out.SourceFingerprint = fingerprint
	return out, nil
}

func (s *plainPlanSnapshot) BuildDataset(ctx context.Context, build PlanDatasetBuildRequest) (encryptedfs.DatasetBuildResult, error) {
	var out encryptedfs.DatasetBuildResult
	if err := ctx.Err(); err != nil {
		return out, err
	}
	r := build.Request
	f := s.filesystem
	if s.plan != nil || !s.candidate.Defined() || r.Epoch != 0 || r.PlanID != f.plan.ID || r.DatasetID != f.plan.BucketID || r.Branch != f.plan.Branch || len(r.Bindings) != 1 || r.Bindings[0].Manifest != f.binding || !r.Bindings[0].Root.Equals(s.candidate) {
		return out, fmt.Errorf("plain UnixFS requires its exact prepared root")
	}
	plan, err := s.staging.Plan(cid.Undef, s.candidate)
	if err != nil {
		return out, err
	}
	s.plan = &plan
	out.Root = plan.Root
	out.MALTObjects = len(plan.Candidates)
	out.ImmutableBlocks = len(plan.Blocks)
	return out, nil
}

func (s *plainPlanSnapshot) Freeze(ctx context.Context, directory string) error {
	if s.plan == nil {
		return fmt.Errorf("plain snapshot has no prepared root")
	}
	return writeplan.Freeze(ctx, directory, *s.plan)
}

func (s *plainPlanSnapshot) Publish(ctx context.Context) error {
	if s.plan == nil {
		return fmt.Errorf("plain snapshot has no prepared root")
	}
	return s.plan.Persist(ctx, s.filesystem.blocks, s.filesystem.graph)
}

func (s *plainPlanSnapshot) Close() error { return s.staging.Close() }
