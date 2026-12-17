package gateway_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-client/unixfs"
	encryptedfs "github.com/dewebprotocol/malt-client/unixfs/encrypted"
	model "github.com/dewebprotocol/malt-client/unixfs/model"
	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
)

func TestPlainWorkspacePublishesNativeUnixFS(t *testing.T) {
	for _, kind := range []unixfs.LayoutKind{unixfs.LayoutFlatV1, unixfs.LayoutRootedV1} {
		t.Run(string(kind), func(t *testing.T) {
			ctx := t.Context()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			store := memory.New()
			defer store.Close()
			client, _ := fixtureForBucket(t, store, string(kind))
			bucket, err := client.GetBucket(ctx)
			check(err)
			if string(bucket.Layout) != string(kind) || bucket.Encryption != "" {
				t.Fatalf("Bucket format mismatch: %+v", bucket)
			}
			source := t.TempDir()
			check(os.MkdirAll(filepath.Join(source, "docs", "empty"), 0700))
			top := filepath.Join(source, "readme")
			check(os.WriteFile(top, []byte("working copy"), 0600))
			big := bytes.Repeat([]byte("A"), model.DefaultChunkSize+1)
			check(os.WriteFile(filepath.Join(source, "docs", "data.bin"), big, 0600))
			now := time.Now().UTC()
			b := backup.Binding{ID: "bind1", Name: "local", PathName: "local", Source: source, CreatedAt: now}
			p := backup.Plan{ID: "plan1", BucketID: "bkt_docs", Branch: "main", Name: "docs", Layout: string(kind), Bindings: []backup.Binding{b}, CreatedAt: now, UpdatedAt: now}
			encrypted := p
			encrypted.Encryption = "e2ee"
			if _, err := backup.NewPlainPlanFilesystem(encrypted, kind, client, client, client, client); err == nil {
				t.Fatal("encrypted Bucket selected a plain writer")
			}
			fs, err := backup.NewPlainPlanFilesystem(p, kind, client, client, client, client)
			check(err)
			operation := t.TempDir()
			snapshot, err := fs.BeginSnapshot(ctx, maltcid.BackendKindIPA, filepath.Join(operation, "temporary"))
			check(err)
			sourceRoot, err := os.OpenRoot(source)
			check(err)
			prepared, err := snapshot.PrepareBinding(ctx, encryptedfs.BindingSource{
				DatasetID: p.BucketID, DatasetName: p.Name, Branch: p.Branch,
				BindingID: b.ID, BindingName: b.Name, PathName: b.PathName, Root: sourceRoot, Source: source,
			})
			check(sourceRoot.Close())
			check(err)
			fingerprint, err := backup.FingerprintSource(ctx, source)
			check(err)
			if prepared.SourceFingerprint != fingerprint || prepared.EncryptedBytes != 0 || prepared.Files != 2 {
				t.Fatal("workspace scan differs from prepared snapshot")
			}
			built, err := snapshot.BuildDataset(ctx, backup.PlanDatasetBuildRequest{Request: encryptedfs.DatasetBuildRequest{
				DatasetID: p.BucketID, DatasetName: p.Name, PlanID: p.ID, Branch: p.Branch, Bindings: []encryptedfs.PreparedBinding{prepared},
			}})
			check(err)
			frozen := filepath.Join(operation, "frozen")
			check(snapshot.(interface {
				Freeze(context.Context, string) error
			}).Freeze(ctx, frozen))
			check(snapshot.Close())
			check(fs.RecoverSnapshots(ctx, filepath.Join(operation, "temporary")))
			check(os.WriteFile(top, []byte("later edit"), 0600))
			publish := fs.(interface {
				PublishFrozen(context.Context, string, cid.Cid) error
			})
			if err := publish.PublishFrozen(ctx, frozen, cid.MustParse("bafkqaaa")); err == nil {
				t.Fatal("accepted mismatching candidate")
			}
			if _, err := client.AuthenticationCandidate(ctx, built.Root); err == nil {
				t.Fatal("publication before replay")
			}
			check(publish.PublishFrozen(ctx, frozen, built.Root))
			reader, err := unixfs.NewReader(unixfs.ReaderOptions{Layout: kind, Remote: client, Blocks: client})
			check(err)
			root, err := reader.Stat(ctx, built.Root, "")
			check(err)
			if len(root.Entries) != 2 {
				t.Fatalf("extra workspace entry in native tree: %+v", root.Entries)
			}
			read, err := reader.ReadFile(ctx, built.Root, "readme")
			check(err)
			if string(read.Body) != "working copy" {
				t.Fatalf("changed frozen bytes: %q", read.Body)
			}

			// A new device knows the Bucket format but has no local plan ID,
			// name, Binding ID, or keyring. Top-level files must survive.
			restore, err := backup.NewRestorePlan(p.BucketID, "other", "main")
			check(err)
			restore.Layout = string(kind)
			fresh, err := backup.NewPlainPlanFilesystem(restore, kind, client, client, client, client)
			check(err)
			view, err := fresh.LoadDataset(ctx, built.Root, p.BucketID, "main", nil)
			check(err)
			dest := filepath.Join(t.TempDir(), "copy")
			check(fresh.RestoreBinding(ctx, view, "workspace", dest, nil))
			payload, err := os.ReadFile(filepath.Join(dest, "docs", "data.bin"))
			check(err)
			if !bytes.Equal(big, payload) {
				t.Fatal("chunked file bytes changed")
			}
			if stat, err := os.Stat(filepath.Join(dest, "docs", "empty")); err != nil || !stat.IsDir() {
				t.Fatalf("missing empty directory: %v", err)
			}
		})
	}
}
