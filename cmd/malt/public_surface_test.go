package main

import (
	"slices"
	"testing"

	"github.com/spf13/cobra"
)

func TestRootCommandExposesSupportedApplications(t *testing.T) {
	want := []string{"add", "app", "auth", "backup", "bucket", "cat", "conflict", "daemon", "gateway", "init", "login", "merkledag", "mount", "recovery", "resolve", "restore", "rm", "root", "signing-key", "stat", "sync", "todo", "unmount", "verify", "workspace"}
	var got []string
	for _, command := range rootCmd.Commands() {
		if !command.Hidden {
			got = append(got, command.Name())
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("public commands = %v, want %v", got, want)
	}
}

func TestWorkspaceAndBucketFormatFlags(t *testing.T) {
	for _, action := range []string{"fetch", "status", "commit", "push"} {
		cmd, _, err := rootCmd.Find([]string{"workspace", action})
		if err != nil || cmd.Name() != action || !cmd.Runnable() || cmd.ValidateArgs(nil) == nil ||
			cmd.ValidateArgs([]string{"docs"}) != nil || cmd.ValidateArgs([]string{"one", "two"}) == nil {
			t.Fatalf("workspace %s must require one plan: %v", action, err)
		}
		if (cmd.Flag("message") != nil) != (action == "commit") {
			t.Fatalf("unexpected workspace %s message flag", action)
		}
	}
	for _, path := range [][]string{{"bucket", "create"}, {"gateway", "serve"}} {
		cmd, _, err := rootCmd.Find(path)
		if err != nil || cmd.Flag("encryption") == nil || cmd.Flag("encryption").DefValue != "" {
			t.Fatalf("%v must support optional encryption: %v", path, err)
		}
	}
}

func TestGatewayHostingRequiresExplicitServe(t *testing.T) {
	group, _, err := rootCmd.Find([]string{"gateway"})
	if err != nil || group.Name() != "gateway" || group.Runnable() {
		t.Fatalf("gateway must be a non-runnable group: %v", err)
	}
	serve, _, err := rootCmd.Find([]string{"gateway", "serve"})
	if err != nil || serve.Parent() != group || serve.Name() != "serve" || !serve.Runnable() {
		t.Fatalf("missing explicit gateway serve command: %v", err)
	}
	for flag, want := range map[string]string{"listen": "127.0.0.1:7447", "layout": "flat-v1"} {
		if f := serve.Flags().Lookup(flag); f == nil || f.DefValue != want {
			t.Fatalf("gateway serve --%s must default to %s", flag, want)
		}
	}
	for _, name := range []string{"data", "bucket", "token-file"} {
		f := serve.Flags().Lookup(name)
		if f == nil || !slices.Contains(f.Annotations[cobra.BashCompOneRequiredFlag], "true") {
			t.Fatalf("gateway serve --%s must be required", name)
		}
	}
}

func TestDaemonLifecycleCommandsSuppressCobraNoise(t *testing.T) {
	for _, command := range []*cobra.Command{daemonStartCmd, daemonStatusCmd, daemonStopCmd, daemonRestartCmd} {
		if !command.SilenceUsage || !command.SilenceErrors {
			t.Fatalf("%s must suppress usage and duplicate runtime errors", command.Name())
		}
	}
}

func TestAddExposesBothAuthenticationTargets(t *testing.T) {
	if addCmd.Flag("target") == nil || addCmd.Flag("file-layout") == nil || addCmd.Flag("dir-layout") == nil {
		t.Fatal("add command does not expose Merkle DAG target/layout flags")
	}
}

func TestContentCommandsExposeStableRangeAndCandidateContracts(t *testing.T) {
	if statCmd.Use != "stat <trusted-root|alias> [path]" {
		t.Fatalf("stat use = %q", statCmd.Use)
	}
	if catCmd.Flag("offset") == nil || catCmd.Flag("length") == nil {
		t.Fatal("cat command does not expose paired range flags")
	}
	if rmCmd.Use != "rm <trusted-root|alias> <path>" {
		t.Fatalf("rm use = %q", rmCmd.Use)
	}
	if merkleDAGResolveCmd.Use != "resolve <trusted-root-cid> [path]" || merkleDAGCatCmd.Flag("offset") == nil || merkleDAGCatCmd.Flag("length") == nil {
		t.Fatal("Merkle DAG compatibility command contract is incomplete")
	}
}
