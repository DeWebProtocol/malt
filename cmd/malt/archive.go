package main

import (
	"errors"
	"fmt"

	"github.com/dewebprotocol/malt-client/application/backup"
	localruntime "github.com/dewebprotocol/malt-client/internal/runtime"
	"github.com/dewebprotocol/malt-client/transport"
	cid "github.com/ipfs/go-cid"
	"github.com/spf13/cobra"
)

func init() {
	backupCmd.AddCommand(newArchiveCommand())
}

func newArchiveCommand() *cobra.Command {
	var bucket, branch, selected string
	var ordinary bool
	cmd := &cobra.Command{
		Use:   "archive [plan] <directory>",
		Short: "Save a verified plaintext snapshot under <directory>/<root> without updating the remote",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			root, err := cid.Parse(selected)
			if err != nil {
				return fmt.Errorf("invalid archive Root: %w", err)
			}
			if bucket == "" && (len(args) != 2 || ordinary || cmd.Flags().Changed("branch")) ||
				bucket != "" && len(args) != 1 {
				return fmt.Errorf("use archive <plan> <directory> or archive --bucket <bucket> [--branch <branch>] [--unixfs] <directory>")
			}
			services, err := configuredRuntimeServices()
			if err != nil {
				return err
			}
			cfg, err := services.Config()
			if err != nil {
				return err
			}
			var plan backup.Plan
			if bucket == "" {
				store, err := services.PlanStore(cfg)
				if err != nil {
					return err
				}
				plan, err = store.Get(args[0])
				if err != nil {
					return err
				}
			} else {
				opts, err := localruntime.RequiredGatewayOptions(cfg, "", "")
				if err != nil {
					return err
				}
				account, err := transport.New(opts)
				if err != nil {
					return err
				}
				remote, err := resolveBucket(cmd.Context(), account, bucket)
				if err != nil {
					return err
				}
				plan, err = backup.NewRestorePlan(remote.ID, remote.Name, branch)
				if err != nil {
					return err
				}
			}
			var archived string
			destination := args[len(args)-1]
			if ordinary {
				archived, err = services.ArchiveUnixFS(cmd.Context(), cfg, plan.BucketID, plan.Branch, root, destination)
			} else {
				service, buildErr := services.PlanService(cfg, plan)
				if buildErr != nil {
					return buildErr
				}
				archived, err = service.ArchiveTo(cmd.Context(), destination, root)
				err = errors.Join(err, service.Close())
			}
			if err != nil {
				return daemonCommandError(err)
			}
			printJSON(map[string]any{"bucket_id": plan.BucketID, "branch": plan.Branch, "root": root.String(), "plaintext_directory": archived})
			return nil
		},
	}
	cmd.Flags().StringVar(&bucket, "bucket", "", "Select a Bucket by name or ID instead of a local backup plan")
	cmd.Flags().StringVar(&branch, "branch", "main", "Select the branch for --bucket")
	cmd.Flags().BoolVar(&ordinary, "unixfs", false, "Archive the current ordinary Flat or Rooted UnixFS branch Head instead of an encrypted backup plan")
	cmd.Flags().StringVar(&selected, "root", "", "Exact independently selected Root CID to archive (required)")
	_ = cmd.MarkFlagRequired("root")
	return cmd
}
