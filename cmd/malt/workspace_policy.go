package main

import (
	"fmt"
	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/spf13/cobra"

	"github.com/dewebprotocol/malt-client/policy"
)

func newWorkspacePolicyCommand() *cobra.Command {
	group := &cobra.Command{Use: "policy", Short: "Configure this device's workspace behavior"}
	var overrides policy.Options
	var name string
	var enable bool
	run := func(cmd *cobra.Command, args []string) error {
		cfg, err := loadRuntimeConfig()
		if err != nil {
			return err
		}
		store, err := backup.OpenPlanStore(cfg.Backup.PlansPath)
		if err != nil {
			return err
		}
		catalog := cfg.Workspace.PolicyCatalog()
		var plan backup.Plan
		if cmd.Name() == "set" {
			plan, err = store.SetPolicy(args[0], catalog, name, overrides, enable)
		} else {
			plan, err = store.Get(args[0])
		}
		if err != nil {
			return err
		}
		effective, err := plan.ResolvePolicy(catalog)
		if err != nil {
			return fmt.Errorf("resolve policy for %s: %w", plan.Name, err)
		}
		local := plan.Overrides
		if plan.Every > 0 {
			local.Interval = plan.Every.String()
		}
		return writeWorkspaceJSON(cmd, map[string]any{
			"plan": plan.Name, "enabled": plan.Scheduled(), "overrides": local, "policy": effective,
		})
	}
	set := &cobra.Command{
		Use:   "set <plan> --profile <name> [--enable]",
		Short: "Replace local policy overrides and disable automation unless --enable is set",
		Args:  cobra.ExactArgs(1), RunE: run,
	}
	f := set.Flags()
	f.StringVar(&name, "profile", "", "sync-drive, backup, git-like, mirror or a named profile in workspace.sync.profiles")
	_ = set.MarkFlagRequired("profile")
	f.BoolVar(&enable, "enable", false, "Enable background actions in the local daemon")
	f.StringVar(&overrides.Commit, "commit", "", "manual, scheduled, on-stable or never")
	f.StringVar(&overrides.Push, "push", "", "manual, on-commit or never")
	f.StringVar(&overrides.Fetch, "fetch", "", "manual, on-publish, poll or subscribe")
	f.StringVar(&overrides.Pull, "pull", "", "manual, auto or never")
	f.StringVar(&overrides.Merge, "merge", "", "Gateway merge behavior (auto or preserve)")
	f.StringVar(&overrides.Conflict, "conflict", "", "Local handling of preserved conflicts (notify or merge)")
	f.StringVar(&overrides.Offline, "offline", "", "Coalesce edits or freeze a signed snapshot (coalesce or freeze)")
	f.StringVar(&overrides.Debounce, "debounce", "", "Wait for local edits to settle (e.g. 2s)")
	f.StringVar(&overrides.Interval, "interval", "", "Polling or backup interval (minimum 5s)")
	group.AddCommand(set, &cobra.Command{
		Use: "show <plan>", Short: "Show effective local policy and overrides", Args: cobra.ExactArgs(1), RunE: run,
	})
	return group
}
