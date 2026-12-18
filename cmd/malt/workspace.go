package main

import (
	"encoding/json"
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
	group.AddCommand(newWorkspaceIgnoreCommand())
	for _, action := range []struct{ name, help string }{
		{"status", "Show local changes and the last observed remote revision"},
		{"fetch", "Observe the remote head without changing local files or their base"},
		{"commit", "Record a signed local snapshot without publishing it"},
		{"push", "Recheck ignore rules and publish the frozen local commit"},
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
	case "preview":
		result, err = service.IgnorePreview(ctx)
	case "list":
		result, err = service.IgnoreList(ctx)
	case "check":
		binding, _ := cmd.Flags().GetString("binding")
		result, err = service.IgnoreCheck(ctx, binding, args[1])
	case "untrack":
		yes, _ := cmd.Flags().GetBool("yes")
		if !yes {
			return fmt.Errorf("pass --yes to stage removal from the shared version, keeping the local copy. Scheduled sync may publish the commit")
		}
		binding, _ := cmd.Flags().GetString("binding")
		result, err = service.IgnoreUntrack(ctx, binding, args[1])
	case "add":
		err = service.IgnoreAdd(ctx, args[1])
		result = map[string]string{"plan": plan.Name, "added": args[1]}
	case "approve":
		err = service.IgnoreApprove(ctx, args[1])
		result = map[string]string{"plan": plan.Name, "approved": args[1]}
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
	return writeWorkspaceJSON(cmd, result)
}

func writeWorkspaceJSON(cmd *cobra.Command, result any) error {
	out := json.NewEncoder(cmd.OutOrStdout())
	out.SetIndent("", "  ")
	return out.Encode(result)
}
