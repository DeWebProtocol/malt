package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(newWorkspaceCommand())
}

func newWorkspaceCommand() *cobra.Command {
	group := &cobra.Command{
		Use: "workspace", Short: "Inspect and publish a bound local working tree",
	}
	for _, action := range []struct{ name, help string }{
		{"status", "Show local changes and the last observed remote revision"},
		{"fetch", "Observe the remote head without changing local files or their base"},
		{"commit", "Record a signed local snapshot without publishing it"},
		{"push", "Publish the pending local commit without rescanning the working tree"},
	} {
		sub := &cobra.Command{
			Use: action.name + " <plan>", Short: action.help,
			Args: cobra.ExactArgs(1), RunE: runWorkspace,
		}
		if action.name == "commit" {
			sub.Flags().StringP("message", "m", "", "Bucket commit message")
		}
		group.AddCommand(sub)
	}
	return group
}

// Use the same plan service and cross-process lease as scheduled sync.
func runWorkspace(cmd *cobra.Command, args []string) (resultErr error) {
	services, err := configuredRuntimeServices()
	if err != nil {
		return err
	}
	cfg, err := services.Config()
	if err != nil {
		return err
	}
	store, err := services.PlanStore(cfg)
	if err != nil {
		return err
	}
	plan, err := store.Get(args[0])
	if err != nil {
		return err
	}
	service, err := services.PlanService(cfg, plan)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, service.Close()) }()
	ctx := cmd.Context()
	var result any
	switch cmd.Name() {
	case "status":
		result, err = service.WorkspaceStatus(ctx)
	case "fetch":
		result, err = service.Fetch(ctx)
	case "commit":
		message, _ := cmd.Flags().GetString("message")
		result, err = service.Commit(ctx, message)
	case "push":
		result, err = service.Push(ctx)
	default:
		return fmt.Errorf("unsupported workspace command %q", cmd.Name())
	}
	if err != nil {
		return daemonCommandError(err)
	}
	printJSON(result)
	return nil
}
