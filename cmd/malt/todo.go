package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/dewebprotocol/malt-client/internal/strictjson"
	"github.com/spf13/cobra"
)

var (
	taskID     = regexp.MustCompile("^[a-z0-9-]{1,64}$")
	requestID  = regexp.MustCompile("^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$")
	errAdapter = errors.New(`{"code":"ADAPTER_UNAVAILABLE"}`)
	errTodo    = errors.New(`{"code":"INVALID_TODO_VIEW"}`)
)

func init() {
	rootCmd.AddCommand(newTodoCommand())
}

func newTodoCommand() *cobra.Command {
	var profile, root string
	todo := &cobra.Command{Use: "todo", Short: "Query a pinned Todo installation or propose a single completion"}
	todo.PersistentFlags().StringVar(&profile, "profile", "default", "Local app connection")
	todo.PersistentFlags().StringVar(&root, "root", "", "Explicit data Root for this invocation only")
	run := func(cmd *cobra.Command, args []string) error {
		argv, err := todoArguments(cmd, args)
		if err != nil {
			return err
		}
		dir, err := profilesDir()
		if err != nil {
			return err
		}
		p, err := loadProfile(dir, profile)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Minute)
		defer cancel()
		output, err := p.project(ctx, root, argv, false)
		if err != nil {
			return err
		}
		_, err = cmd.OutOrStdout().Write(append(output, '\n'))
		return err
	}
	projects := &cobra.Command{Use: "projects", Short: "List project IDs and titles at the selected Root", Args: cobra.NoArgs, RunE: run}
	tree := &cobra.Command{Use: "tree", Short: "Read the project tree, effective priorities and blockers", Args: cobra.NoArgs, RunE: run}
	tree.Flags().Bool("details", false, "Include descriptions and due dates")
	board := &cobra.Command{Use: "board", Short: "Read the project's board cards", Args: cobra.NoArgs, RunE: run}
	propose := &cobra.Command{Use: "propose", Short: "Prepare an intent for review on a separate device"}
	complete := &cobra.Command{Use: "complete <task-id>", Short: "Propose completing one available leaf without sending a write", Args: cobra.ExactArgs(1), RunE: run}
	complete.Flags().String("request", "", "Request ID from an open Studio approval (omit for navigation only)")
	for _, cmd := range []*cobra.Command{tree, board, complete} {
		cmd.Flags().String("project", "", "Project root ID or unique name (required)")
	}
	for _, cmd := range []*cobra.Command{projects, tree, board, complete} {
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
	}
	propose.AddCommand(complete)
	todo.AddCommand(projects, tree, board, propose)
	return todo
}

func todoArguments(cmd *cobra.Command, args []string) ([]string, error) {
	if cmd.Flags().Changed("root") {
		root, _ := cmd.Flags().GetString("root")
		if strings.TrimSpace(root) == "" {
			return nil, errAppInvalid
		}
	}
	if cmd.Name() == "projects" {
		return []string{"projects"}, nil
	}
	project, _ := cmd.Flags().GetString("project")
	if strings.TrimSpace(project) == "" || len(project) > 1024 {
		return nil, errAppInvalid
	}
	argv := []string{cmd.Name()}
	if cmd.Name() == "complete" {
		if len(args) != 1 || !taskID.MatchString(args[0]) {
			return nil, errAppInvalid
		}
		argv = []string{"propose", "complete"}
		if cmd.Flags().Changed("request") {
			id, _ := cmd.Flags().GetString("request")
			if !requestID.MatchString(id) {
				return nil, errAppInvalid
			}
			argv = append(argv, "--request", id)
		}
	}
	if cmd.Name() == "tree" {
		if details, _ := cmd.Flags().GetBool("details"); details {
			argv = append(argv, "--details")
		}
	}
	// A title that starts with a dash must not be parsed as a second option.
	if strings.HasPrefix(project, "-") {
		argv = append(argv, "--project="+project)
	} else {
		argv = append(argv, "--project", project)
	}
	if cmd.Name() == "complete" {
		argv = append(argv, "--", args[0])
	}
	return argv, nil
}

// Every query uses the Reader again. Rotating the token is allowed, but
// changing the service, Bucket or installation requires a new connection.
func (p *appProfile) project(ctx context.Context, root string, argv []string, connecting bool) ([]byte, error) {
	raw, err := readPrivate(p.GrantPath, 8192)
	if err != nil {
		return nil, err
	}
	g, err := parseGrant(raw)
	if err != nil {
		return nil, err
	}
	if !connecting && (g.bucket != p.Bucket || g.gateway != p.Gateway) {
		return nil, errBinding
	}
	if root == "" {
		root = p.Root
	}
	catalog, err := os.Lstat(p.CatalogPath)
	if err != nil || !catalog.Mode().IsRegular() {
		return nil, errors.New(`{"code":"CATALOG_UNAVAILABLE"}`)
	}
	adapter, err := todoAdapter()
	if err != nil {
		return nil, err
	}
	var result []byte
	_, err = loadVerifiedApp(ctx, g, root, func(snapshot verifiedApp) error {
		var lock struct{ ID, Version, Root string }
		if json.Unmarshal(snapshot.Lock, &lock) != nil || lock.ID != "studio.todo" {
			return errBinding
		}
		if !connecting && (lock.ID != p.App || lock.Version != p.Version || lock.Root != p.ReleaseRoot) {
			return errBinding
		}
		result, err = runTodo(ctx, adapter, append([]string{"--catalog", p.CatalogPath}, argv...), snapshot)
		if err != nil {
			return err
		}
		if connecting {
			p.Gateway, p.Bucket, p.Root = g.gateway, g.bucket, snapshot.Root
			p.App, p.Version, p.ReleaseRoot = lock.ID, lock.Version, lock.Root
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// The adapter is part of the trusted local installation. Neither a project
// nor an app release can choose the executable, script or working directory.
func todoAdapter() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", errAdapter
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return "", errAdapter
	}
	entry := filepath.Join(filepath.Dir(exe), "malt-todo.mjs")
	info, err := os.Lstat(entry)
	if err != nil || !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm()&0022 != 0 {
		return "", errAdapter
	}
	return entry, nil
}

func runTodo(ctx context.Context, entry string, args []string, snapshot verifiedApp) ([]byte, error) {
	data, err := json.Marshal(snapshot)
	if err != nil {
		return nil, errTodo
	}
	cmd := exec.CommandContext(ctx, "node", append([]string{entry}, args...)...)
	cmd.Dir = filepath.Dir(entry)
	cmd.Env = []string{}
	if runtime.GOOS == "windows" {
		cmd.Env = []string{"SystemRoot=" + os.Getenv("SystemRoot")}
	}
	cmd.Stdin = bytes.NewReader(data)
	var out bytes.Buffer
	cmd.Stdout = &out
	// The adapter never needs shell startup files, inherited Node options,
	// proxy credentials or a user's configuration. Never relay its stderr.
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return nil, errAdapter
		}
		return nil, errTodo
	}
	raw := bytes.TrimSpace(out.Bytes())
	var response struct {
		App, Root string
		Bucket    string `json:"bucket_id"`
	}
	if len(raw) > 26<<20 || strictjson.ValidateUnicode(raw) != nil || strictjson.RejectDuplicateKeys(raw) != nil ||
		json.Unmarshal(raw, &response) != nil || response.App != "studio.todo" || response.Bucket != snapshot.Bucket || response.Root != snapshot.Root {
		return nil, errTodo
	}
	return raw, nil
}
