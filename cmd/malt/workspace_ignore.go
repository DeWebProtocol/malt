package main

import (
	"fmt"
	"os"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func newWorkspaceIgnoreCommand() *cobra.Command {
	group := &cobra.Command{Use: "ignore", Short: "Manage ignore rules for untracked workspace files"}
	for _, action := range []struct {
		use, help string
		count     int
	}{
		{"list <plan>", "Show active sources and local rules", 1},
		{"add <plan> <pattern>", "Append a device-only ignore rule to this plan", 2},
		{"check <plan> <path>", "Explain the decision for a binding-relative path", 2},
		{"preview <plan>", "Preview the active policy and changes requiring review", 1},
		{"untrack <plan> <path>", "Commit removal from the next shared version and keep the ignored local copy", 2},
		{"approve <plan> <digest>", "Approve the exact policy shown by preview", 2},
	} {
		sub := &cobra.Command{
			Use: action.use, Short: action.help, Args: cobra.ExactArgs(action.count), RunE: runWorkspace,
		}
		if sub.Name() == "untrack" {
			sub.Flags().Bool("yes", false, "Confirm removing this tracked path from future published snapshots")
		}
		if sub.Name() == "check" || sub.Name() == "untrack" {
			sub.Flags().String("binding", "", "Binding ID for a multi-directory plan")
		}
		group.AddCommand(sub)
	}
	reset := &cobra.Command{Use: "reset --global", Short: "Restore default global ignore rules", Args: cobra.NoArgs, RunE: resetGlobalIgnore}
	reset.Flags().Bool("global", false, "Replace the configured global ignore rules")
	reset.Flags().Bool("yes", false, "Confirm replacement without a prompt")
	group.AddCommand(reset)
	return group
}

func resetGlobalIgnore(cmd *cobra.Command, _ []string) error {
	global, _ := cmd.Flags().GetBool("global")
	if !global {
		return fmt.Errorf("specify --global to reset the global ignore file")
	}
	cfg, path, err := loadConfigForUpdate()
	if err != nil {
		return err
	}
	yes, _ := cmd.Flags().GetBool("yes")
	if !yes {
		yes, err = confirmAtTerminal(cmd, fmt.Sprintf("Replace %q with the default ignore rules?", cfg.Workspace.Ignore.GlobalFile))
		if err != nil {
			return err
		}
		if !yes {
			return fmt.Errorf("global reset not confirmed, rerun with --global --yes to replace the rules")
		}
	}
	if err := installGlobalIgnore(cfg, path, true); err != nil {
		return err
	}
	return writeWorkspaceJSON(cmd, map[string]string{"reset": cfg.Workspace.Ignore.GlobalFile})
}

func confirmBindingPreview(cmd *cobra.Command, preview backup.IgnorePreview) error {
	input, ok := cmd.InOrStdin().(*os.File)
	if !ok || cmd.Flag("yes") == nil || !term.IsTerminal(int(input.Fd())) {
		return nil
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Workspace preview: %d included (%d bytes), %d ignored (%d bytes). Contents of skipped directories are not counted.\n", preview.Included, preview.IncludedBytes, preview.Ignored, preview.IgnoredBytes)
	if len(preview.Examples) > 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "Ignored examples: %q\n", preview.Examples)
	}
	for _, warning := range preview.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %q\n", warning)
	}
	for _, change := range preview.Changes {
		fmt.Fprintf(cmd.ErrOrStderr(), "Review: %q\n", change)
	}
	yes, _ := cmd.Flags().GetBool("yes")
	if !yes {
		ok, err := confirmAtTerminal(cmd, "Bind this directory with the current ignore settings?")
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("binding cancelled")
		}
	}
	return nil
}
