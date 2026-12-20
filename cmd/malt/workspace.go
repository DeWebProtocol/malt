package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(newWorkspaceCommand())
}

func newWorkspaceCommand() *cobra.Command {
	group := &cobra.Command{
		Use: "workspace", Short: "Inspect and publish a bound local working tree",
	}
	group.AddCommand(newWorkspaceIgnoreCommand(), newWorkspacePolicyCommand())
	for _, action := range []struct{ name, help string }{
		{"status", "Show local changes and the last fetched Bucket branches"},
		{"diff", "List changes against the last workspace index"},
		{"pull", "Fetch and install a locally accepted head into a clean workspace"},
		{"checkout", "Install an exact previously fetched and locally accepted head"},
		{"merge", "Reconcile a preserved local conflict with the accepted remote head"},
		{"fetch", "Refresh all Bucket refs without changing local files or their base"},
		{"commit", "Record a signed local snapshot without publishing it"},
		{"push", "Recheck ignore rules and publish the frozen local commit"},
	} {
		sub := &cobra.Command{
			Use: action.name + " <plan>", Short: action.help,
			Args: cobra.ExactArgs(1), RunE: runWorkspace,
		}
		if action.name == "checkout" {
			sub.Flags().String("commit", "", "Fetched commit ID")
			sub.Flags().String("root", "", "Fetched root CID")
			sub.Flags().Uint64("revision", 0, "Fetched branch revision")
			for _, key := range []string{"commit", "root", "revision"} {
				_ = sub.MarkFlagRequired(key)
			}
		}
		if action.name == "commit" || action.name == "merge" {
			sub.Flags().StringP("message", "m", "", "Bucket commit message")
		}
		if action.name == "merge" {
			sub.Flags().String("expect", "", "Conflict version from malt workspace status")
			_ = sub.MarkFlagRequired("expect")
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
	service, err := services.OpenWorkspace(args[0])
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
		result = map[string]string{"plan": service.PlanName(), "added": args[1]}
	case "approve":
		err = service.IgnoreApprove(ctx, args[1])
		result = map[string]string{"plan": service.PlanName(), "approved": args[1]}
	case "status":
		result, err = service.WorkspaceStatus(ctx)
	case "diff":
		status, statusErr := service.WorkspaceStatus(ctx)
		result, err = status.Changes, statusErr
	case "pull":
		result, err = service.Pull(ctx)
	case "checkout":
		commit, _ := cmd.Flags().GetString("commit")
		root, _ := cmd.Flags().GetString("root")
		revision, _ := cmd.Flags().GetUint64("revision")
		result, err = service.Checkout(ctx, bucketsync.Head{CommitID: commit, Root: root, Revision: revision})
	case "merge":
		expected, _ := cmd.Flags().GetString("expect")
		message, _ := cmd.Flags().GetString("message")
		merged, mergeErr := service.Merge(ctx, expected, message)
		return writeWorkspacePublication(cmd, merged, mergeErr)
	case "fetch":
		result, err = service.Fetch(ctx)
	case "commit":
		message, _ := cmd.Flags().GetString("message")
		result, err = service.Commit(ctx, message)
	case "push":
		pushed, pushErr := service.Push(ctx)
		return writeWorkspacePublication(cmd, pushed, pushErr)
	default:
		return fmt.Errorf("unsupported workspace command %q", cmd.Name())
	}
	if err != nil {
		return daemonCommandError(err)
	}
	return writeWorkspaceJSON(cmd, result)
}

// A durable receipt and a local checkout failure can arrive together.
// Keep the receipt on stdout and the recovery instructions in the error.
func writeWorkspacePublication(cmd *cobra.Command, result *backup.Result, err error) error {
	if err == nil {
		return writeWorkspaceJSON(cmd, result)
	}
	if result == nil || result.Push.Result.Status == "" {
		return daemonCommandError(err)
	}
	status := result.Push.Result.Status
	if status == "fast_forward" || status == "merged" {
		err = &workspacePublishedError{status: status, plan: result.PlanID, cause: err}
	}
	return errors.Join(err, writeWorkspaceJSON(cmd, result))
}

type workspacePublishedError struct {
	status, plan string
	cause        error
}

func (e *workspacePublishedError) Unwrap() error { return e.cause }

func (e *workspacePublishedError) Error() string {
	var root *backup.UnacceptedRootError
	if errors.As(e.cause, &root) {
		action := "accept-observed"
		if root.CandidateRecorded {
			action = "accept"
		}
		return fmt.Sprintf("published (%s). Local checkout awaits approval. Verify the remote root before running `malt root %s %s %s`, then run `malt workspace pull %s`",
			e.status, action, root.Alias, root.Observed, e.plan)
	}
	return fmt.Sprintf("published (%s). Check `malt workspace status %s` before retrying. %v", e.status, e.plan, e.cause)
}

func writeWorkspaceJSON(cmd *cobra.Command, result any) error {
	out := json.NewEncoder(cmd.OutOrStdout())
	out.SetIndent("", "  ")
	return out.Encode(result)
}
