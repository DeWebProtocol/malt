package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/internal/keyring"
	cid "github.com/ipfs/go-cid"
	"github.com/spf13/cobra"
)

func TestWorkspaceMergeRequiresConflictVersion(t *testing.T) {
	cmd := newWorkspaceCommand()
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs([]string{"merge", "docs"})
	if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), `"expect"`) {
		t.Fatalf("missing conflict version: %v", err)
	}
}

func TestWorkspacePublicationPreservesReceiptAndNextStep(t *testing.T) {
	for _, tc := range []struct {
		status, action string
	}{
		{"fast_forward", "accept"},
		{"merged", "accept-observed"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)
			result := &backup.Result{PlanID: "docs"}
			result.Push.Result.Status = tc.status
			result.Push.Result.Commit.ID = "c1"
			root := &backup.UnacceptedRootError{
				Alias: "backup:bkt_docs:main", Observed: cid.MustParse("bafkqaaa"),
				CandidateRecorded: tc.action == "accept",
			}
			err := writeWorkspacePublication(cmd, result, root)
			if !errors.Is(err, backup.ErrUnacceptedRoot) || !errors.Is(err, root) {
				t.Fatalf("lost checkout error: %v", err)
			}
			got := err.Error()
			if !strings.Contains(got, "published ("+tc.status+")") ||
				!strings.Contains(got, "malt root "+tc.action+" "+root.Alias+" "+root.Observed.String()) ||
				!strings.Contains(got, "malt workspace pull docs") || strings.Contains(got, "rerun") {
				t.Fatalf("incorrect recovery instructions: %s", got)
			}
			var receipt backup.Result
			if err := json.Unmarshal(out.Bytes(), &receipt); err != nil || receipt.Push.Result.Status != tc.status || receipt.Push.Result.Commit.ID != "c1" {
				t.Fatalf("lost published commit: %s, %v", out.String(), err)
			}
		})
	}
}

func TestWorkspacePublicationRequiresReceipt(t *testing.T) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	for _, result := range []*backup.Result{nil, {PlanID: "docs", Pending: true}} {
		err := writeWorkspacePublication(cmd, result, backup.ErrPendingWorkspace)
		if !errors.Is(err, backup.ErrPendingWorkspace) || strings.Contains(err.Error(), "published") || out.Len() != 0 {
			t.Fatalf("reported an unacknowledged push: %s %v", out.String(), err)
		}
	}
	result := &backup.Result{PlanID: "docs"}
	result.Push.Result.Status = "branched"
	err := writeWorkspacePublication(cmd, result, backup.ErrBackupConflict)
	if !errors.Is(err, backup.ErrBackupConflict) || !strings.Contains(out.String(), `"branched"`) || strings.Contains(err.Error(), "workspace pull") {
		t.Fatalf("lost conflict receipt: %s %v", out.String(), err)
	}
}

func TestBoundWorkspaceUsesBucketFormatWithoutKeyringFallback(t *testing.T) {
	for _, tc := range []struct {
		name, format string
		plain        bool
	}{
		{"flat", `"layout":"flat-v1"`, true},
		{"rooted", `"layout":"rooted-v1"`, true},
		{"encrypted", `"layout":"flat-v1","encryption":"e2ee"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previousConfig, previousTransport, previousBucket := cfgFile, http.DefaultTransport, bindBucket
			t.Cleanup(func() { cfgFile, http.DefaultTransport, bindBucket = previousConfig, previousTransport, previousBucket })
			root := t.TempDir()
			cfgFile, bindBucket = filepath.Join(root, "config.json"), "docs"
			cfg, err := config.Default()
			if err != nil {
				t.Fatal(err)
			}
			cfg.Gateway.BaseURL, cfg.Gateway.APIKey, cfg.Gateway.Bucket = "https://example.test", "test", "docs"
			cfg.Gateway.CredentialPath = filepath.Join(root, "device.json")
			cfg.Backup.KeyringPath = filepath.Join(root, "keys.json")
			cfg.Backup.PlansPath = filepath.Join(root, "plans.json")
			cfg.Backup.HistoryDir = filepath.Join(root, "history")
			cfg.Daemon.StatePath = filepath.Join(root, "trust.json")
			cfg.Workspace.StatePath = filepath.Join(root, "workspace.json")
			if err := config.Write(cfgFile, cfg); err != nil {
				t.Fatal(err)
			}

			metadata := `{"id":"docs","name":"docs","tenant_id":"team","role":"owner",` + tc.format + `}`
			var requests []string
			http.DefaultTransport = archiveHTTP(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.URL.Path)
				var data string
				switch req.URL.Path {
				case "/v1/buckets":
					data = `{"buckets":[` + metadata + `]}`
				case "/v1/buckets/docs":
					data = metadata
				case "/v1/buckets/docs/branches":
					data = `{"revision":1,"default_branch":"main","branches":[{"bucket_id":"docs","name":"main","kind":"main","state":"open","revision":0}]}`
				default:
					t.Fatalf("unexpected request %s", req.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
			})
			source := t.TempDir()
			if err := os.WriteFile(filepath.Join(source, "file.txt"), []byte("local"), 0600); err != nil {
				t.Fatal(err)
			}
			bind := &cobra.Command{}
			bind.SetContext(t.Context())
			if err := runBackupBind(bind, []string{source}); err != nil {
				t.Fatal(err)
			}
			store, err := configuredPlanStore()
			if err != nil {
				t.Fatal(err)
			}
			plan, err := store.Get("docs")
			if err != nil || plan.Plain() != tc.plain || plan.Layout == "" {
				t.Fatalf("bound plan %+v: %v", plan, err)
			}
			run := func(action string) error {
				cmd := newWorkspaceCommand()
				cmd.SetArgs([]string{action, "docs"})
				cmd.SilenceUsage, cmd.SilenceErrors = true, true
				return cmd.ExecuteContext(t.Context())
			}
			requests = nil
			err = run("status")
			if tc.plain && err != nil || !tc.plain && !errors.Is(err, keyring.ErrNotInitialized) {
				t.Fatalf("unexpected workspace status: %v", err)
			}
			if len(requests) != 0 {
				t.Fatalf("status must be local, got %v", requests)
			}
			if !tc.plain {
				return
			}
			if _, err := os.Stat(cfg.Backup.KeyringPath + ".lock"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("ordinary workspace accessed keyring lock: %v", err)
			}
			metadata = `{"id":"docs","name":"docs","tenant_id":"team","role":"owner","layout":"flat-v1","encryption":"e2ee"}`
			if err := run("fetch"); err == nil || !strings.Contains(err.Error(), "encryption differs") {
				t.Fatalf("format change accepted: %v", err)
			}
			if got := strings.Join(requests, ","); got != "/v1/buckets/docs" {
				t.Fatalf("unexpected operations after metadata drift: %s", got)
			}
		})
	}
}
