package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/workspace"
	"github.com/spf13/cobra"
)

func workspaceIgnoreFixture(t *testing.T) *config.Config {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	old := cfgFile
	t.Cleanup(func() { cfgFile = old })
	cfgFile = filepath.Join(home, "client.json")
	cfg, err := config.Default()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Gateway.APIKey = "test-token"
	cfg.Gateway.BaseURL = "https://example.test"
	if err := config.Write(cfgFile, cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func invokeIgnore(t *testing.T, args ...string) ([]byte, error) {
	t.Helper()
	cmd := newWorkspaceCommand()
	var output bytes.Buffer
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(&output)
	cmd.SetArgs(append([]string{"ignore"}, args...))
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.ExecuteContext(t.Context())
	return output.Bytes(), err
}

func TestIgnoreCLIInitializeAndReset(t *testing.T) {
	cfg := workspaceIgnoreFixture(t)
	if err := initCmd.RunE(initCmd, nil); err != nil {
		t.Fatal(err)
	}
	path := cfg.Workspace.Ignore.GlobalFile
	expect := func(want string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("unexpected rules %q: %v", data, err)
		}
	}
	expect(workspace.DefaultIgnoreRules)
	if err := os.WriteFile(path, []byte("custom\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := initCmd.RunE(initCmd, nil); err != nil {
		t.Fatal(err)
	}
	expect("custom\n")
	for _, args := range [][]string{{"reset", "--global"}, {"reset", "--yes"}} {
		if _, err := invokeIgnore(t, args...); err == nil {
			t.Fatal("reset without explicit confirmation")
		}
		expect("custom\n")
	}
	if _, err := invokeIgnore(t, "reset", "--global", "--yes"); err != nil {
		t.Fatal(err)
	}
	expect(workspace.DefaultIgnoreRules)
	cfg.Workspace.Ignore.GlobalFile = cfg.Backup.KeyringPath
	if err := config.Write(cfgFile, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := invokeIgnore(t, "reset", "--global", "--yes"); err == nil {
		t.Fatal("reset overwrote the keyring")
	}
}

func TestIgnoreCLIWorkspaceRulesAndBindingPreview(t *testing.T) {
	cfg := workspaceIgnoreFixture(t)
	oldHTTP, oldBucket, oldBranch := http.DefaultTransport, bindBucket, bindBranch
	t.Cleanup(func() { http.DefaultTransport, bindBucket, bindBranch = oldHTTP, oldBucket, oldBranch })
	bindBucket, bindBranch = "docs", "main"
	const metadata = `{"id":"docs","tenant_id":"team","name":"Docs","role":"owner","layout":"flat-v1"}`
	allowHead := false
	http.DefaultTransport = archiveHTTP(func(req *http.Request) (*http.Response, error) {
		body := metadata
		switch req.Method + " " + req.URL.Path {
		case "GET /v1/buckets":
			body = `{"buckets":[` + metadata + `]}`
		case "GET /v1/buckets/docs":
		case "GET /v1/buckets/docs/branches":
			if !allowHead {
				t.Fatal("preview tried to change workspace refs")
			}
			body = `{"revision":1,"default_branch":"main","branches":[{"bucket_id":"docs","name":"main","kind":"main","state":"open","revision":0}]}`
		default:
			t.Fatalf("unexpected request %s", req.URL)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	root := t.TempDir()
	for name, data := range map[string]string{".gitignore": "*.log\n", "notes.log": "ignore", "keep.txt": "public", "~$test.docx": "local"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	bind := &cobra.Command{}
	bind.Flags().Bool("preview", true, "")
	bind.Flags().Bool("yes", false, "")
	bind.SetIn(strings.NewReader(""))
	bind.SetContext(t.Context())
	var out bytes.Buffer
	bind.SetOut(&out)
	if err := runBackupBind(bind, []string{root}); err != nil {
		t.Fatal(err)
	}
	var p backup.IgnorePreview
	if err := json.Unmarshal(out.Bytes(), &p); err != nil || p.Ignored != 2 || p.Included != 2 || p.Digest == "" {
		t.Fatalf("bad preview %s, %v", out.String(), err)
	}
	store, err := backup.OpenPlanStore(cfg.Backup.PlansPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.FindTarget("docs", "main"); ok || err != nil {
		t.Fatalf("preview bound source: %v", err)
	}
	if err := bind.Flags().Set("preview", "false"); err != nil {
		t.Fatal(err)
	}
	allowHead = true
	out.Reset()
	if err := runBackupBind(bind, []string{root}); err != nil {
		t.Fatal(err)
	}
	plan, err := store.Get("Docs")
	if err != nil || plan.Bindings[0].InitialIgnoreDigest != p.Digest {
		t.Fatalf("binding lost reviewed rules %+v: %v", plan, err)
	}
	http.DefaultTransport = archiveHTTP(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("local command contacted Gateway %s", req.URL)
		return nil, nil
	})
	run := func(receiver any, args ...string) {
		t.Helper()
		data, err := invokeIgnore(t, args...)
		if err != nil {
			t.Fatal(err)
		}
		if receiver != nil {
			if err := json.Unmarshal(data, receiver); err != nil {
				t.Fatalf("bad reply %s, %v", data, err)
			}
		}
	}
	var before, after backup.IgnorePreview
	run(&before, "preview", "Docs")
	run(nil, "add", "Docs", "!notes.log")
	var settings backup.IgnoreSettings
	run(&settings, "list", "Docs")
	if !strings.Contains(settings.Local, "!notes.log") || !strings.Contains(settings.Global, ".DS_Store") {
		t.Fatal("missing ignore rules")
	}
	var check backup.IgnoreExplanation
	run(&check, "check", "Docs", "notes.log", "--binding", plan.Bindings[0].ID)
	if check.Ignored || check.Match.Pattern != "!notes.log" {
		t.Fatalf("local override not applied: %+v", check)
	}
	run(&after, "preview", "Docs")
	if after.Digest == before.Digest || after.Ignored != 1 || len(after.Changes) == 0 {
		t.Fatalf("no review for expanded rules: %+v", after)
	}
	if _, err := invokeIgnore(t, "approve", "Docs", before.Digest); err == nil {
		t.Fatal("approved stale digest")
	}
	run(nil, "approve", "Docs", after.Digest)
	var reviewed backup.IgnorePreview
	run(&reviewed, "preview", "Docs")
	if len(reviewed.Changes) != 0 {
		t.Fatalf("approval not durable: %+v", reviewed)
	}
}
