package main

import (
	"errors"
	"testing"

	filesystemmount "github.com/dewebprotocol/malt-client/filesystem/mount"
	"github.com/spf13/cobra"
)

func TestMountCommandBuildsReadOnlyAcceptedViewSpec(t *testing.T) {
	spec := mountSpec("docs", "bucket-one", "/mnt/docs", "main", "", 0)
	if spec.ID != "docs" || spec.DatasetID != "bucket-one" || spec.Branch != "main" || spec.Mountpoint != "/mnt/docs" || spec.TrustAlias != "docs" {
		t.Fatalf("mount Spec=%#v", spec)
	}
	if spec.CachePolicy != filesystemmount.CacheVerified || spec.WritePolicy != filesystemmount.WriteReadOnly ||
		spec.ConflictPolicy != filesystemmount.ConflictFailReadOnly {
		t.Fatalf("mount policies=%#v", spec)
	}
	override := mountSpec("docs", "bucket-one", "/mnt/docs", "feature", "accepted-docs", 2)
	if override.TrustAlias != "accepted-docs" || override.Branch != "feature" || override.EncryptionEpoch != 2 {
		t.Fatalf("override mount Spec=%#v", override)
	}
}

func TestMountCommandsExposeDaemonControlContract(t *testing.T) {
	if mountAddCmd.Use != "add <id> <dataset-id> <mountpoint>" || mountAddCmd.Flag("branch") == nil ||
		mountAddCmd.Flag("trust-alias") == nil || mountAddCmd.Flag("encryption-epoch") == nil ||
		mountAddCmd.Flag("write-policy") == nil || mountAddCmd.Flag("layout") == nil {
		t.Fatal("mount add command contract is incomplete")
	}
	for _, command := range []*cobra.Command{mountAddCmd, mountListCmd, unmountCmd} {
		if !command.SilenceUsage || !command.SilenceErrors {
			t.Fatalf("%s must suppress usage and duplicate runtime errors", command.CommandPath())
		}
	}
}

func TestMountSpecWithWriteBackPolicy(t *testing.T) {
	mountpoint := t.TempDir()
	spec, err := mountSpecWithPolicy(
		"docs", "bucket-one", mountpoint, "main", "accepted-docs", 0,
		"write_back", "rooted-v1",
	)
	if err != nil {
		t.Fatal(err)
	}
	if spec.WritePolicy != filesystemmount.WriteBack || spec.LayoutPolicy != filesystemmount.LayoutRootedV1 ||
		spec.ConflictPolicy != filesystemmount.ConflictPreserveLocal {
		t.Fatalf("write-back mount policies=%#v", spec)
	}
	if got, err := mountSpecWithPolicy("docs", "bucket", mountpoint, "main", "docs", 0, "write_back", ""); err != nil || got.LayoutPolicy != filesystemmount.LayoutFlatV1 {
		t.Fatalf("default write-back layout=%q error=%v", got.LayoutPolicy, err)
	}
	if _, err := mountSpecWithPolicy("docs", "bucket", mountpoint, "main", "docs", 0, "write_back", "hybrid-v1"); !errors.Is(err, filesystemmount.ErrInvalidSpec) {
		t.Fatalf("unsupported write-back layout error=%v", err)
	}
	if _, err := mountSpecWithPolicy("docs", "bucket", mountpoint, "main", "docs", 0, "read_only", "flat-v1"); err == nil {
		t.Fatal("read-only mount accepted a write layout")
	}
}
