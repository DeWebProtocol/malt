package main

import (
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/transport"
	"github.com/spf13/cobra"
)

func TestBackupBindRequiresRestoreForNonemptyBranch(t *testing.T) {
	for _, tc := range []struct {
		name, branch         string
		create, empty, merge bool
	}{
		{name: "existing main", branch: "main"},
		{name: "existing explicit", branch: "work"},
		{name: "created from main", branch: "work", create: true},
		{name: "created empty despite populated main", branch: "work", create: true, empty: true},
		{name: "extend bound encrypted plan", branch: "main", merge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldConfig, oldHTTP := cfgFile, http.DefaultTransport
			oldBucket, oldBranch, oldCreate, oldMerge := bindBucket, bindBranch, bindCreateBranch, bindMerge
			t.Cleanup(func() {
				cfgFile, http.DefaultTransport = oldConfig, oldHTTP
				bindBucket, bindBranch, bindCreateBranch, bindMerge = oldBucket, oldBranch, oldCreate, oldMerge
			})
			dir := t.TempDir()
			cfgFile = filepath.Join(dir, "config.json")
			bindBucket, bindBranch, bindCreateBranch, bindMerge = "docs", tc.branch, tc.create, tc.merge
			cfg, err := config.Default()
			if err != nil {
				t.Fatal(err)
			}
			cfg.Gateway.BaseURL, cfg.Gateway.APIKey = "https://example.test", "test"
			cfg.Backup.PlansPath = filepath.Join(dir, "plans.json")
			cfg.Backup.HistoryDir = filepath.Join(dir, "history")
			cfg.Workspace.Ignore.GlobalFile = filepath.Join(dir, "ignore")
			if err := config.InstallIgnoreDefaults(cfg.Workspace.Ignore.GlobalFile, false); err != nil {
				t.Fatal(err)
			}
			cfg.Workspace.StatePath = filepath.Join(dir, "workspace.json")
			if err := config.Write(cfgFile, cfg); err != nil {
				t.Fatal(err)
			}
			store, err := backup.OpenPlanStore(cfg.Backup.PlansPath)
			if err != nil {
				t.Fatal(err)
			}
			if tc.merge {
				_, _, err := store.Bind(backup.BindRequest{
					BucketID: "docs", BucketName: "Docs", Branch: tc.branch, Layout: "flat-v1", Encryption: "e2ee",
					Source: t.TempDir(), BindingName: "original",
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			metadata := `{"id":"docs","tenant_id":"team","name":"Docs","role":"owner","layout":"flat-v1"`
			if tc.merge {
				metadata += `,"encryption":"e2ee"`
			}
			metadata += "}"
			fields := `"bucket_id":"docs","state":"open","root":"bafkqaaa","commit_id":"cmt_base","revision":1`
			main := `{"name":"main","kind":"main",` + fields + `}`
			explicit := `{"name":"heads/work","kind":"explicit",` + fields + `}`
			if tc.empty {
				explicit = `{"name":"heads/work","kind":"explicit","bucket_id":"docs","state":"open","revision":0}`
			}
			created := 0
			http.DefaultTransport = archiveHTTP(func(req *http.Request) (*http.Response, error) {
				var body string
				switch req.Method + " " + req.URL.Path {
				case "GET /v1/buckets":
					body = `{"buckets":[` + metadata + `]}`
				case "GET /v1/buckets/docs":
					body = metadata
				case "GET /v1/buckets/docs/head":
					body = main
				case "GET /v1/buckets/docs/branches":
					refs := main
					if !tc.create || created > 0 {
						refs += "," + explicit
					}
					body = `{"revision":3,"default_branch":"main","branches":[` + refs + `]}`
				case "POST /v1/buckets/docs/branches":
					created++
					body = explicit
				default:
					t.Fatalf("unexpected request %v", req.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			err = runBackupBind(cmd, []string{t.TempDir()})
			if tc.create && created != 1 || !tc.create && created != 0 {
				t.Fatalf("branch creates = %d", created)
			}
			plan, found, lookupErr := store.FindTarget("docs", tc.branch)
			if lookupErr != nil {
				t.Fatal(lookupErr)
			}
			if tc.merge || tc.empty {
				if tc.empty {
					remote, e := transport.New(transport.Options{BaseURL: cfg.Gateway.BaseURL, TenantBearerToken: "t", BucketID: "docs", BucketBranch: tc.branch})
					if e != nil {
						t.Fatal(e)
					}
					ws, e := bucketsync.OpenRemoteBranch(cfg.Workspace.StatePath, remote, "docs", tc.branch)
					if e != nil {
						t.Fatal(e)
					}
					refs, e := ws.Status()
					if e != nil || !refs.Initialized || refs.Base != (bucketsync.Head{}) ||
						refs.Refs == nil || refs.Refs.Revision != 3 || len(refs.Refs.Branches) != 2 {
						t.Fatalf("missing empty edit base: %+v, %v", refs, e)
					}
				}
				want := 1
				if tc.merge {
					want = 2
				}
				if err != nil || !found || len(plan.Bindings) != want {
					t.Fatalf("expected %d bindings, got %+v, error %v", want, plan, err)
				}
				return
			}
			if found || err == nil || !strings.Contains(err.Error(), "malt restore --bucket docs --branch "+tc.branch) || tc.create && !strings.Contains(err.Error(), "created") {
				t.Fatalf("nonempty branch blocked restore: found=%v error=%v", found, err)
			}
		})
	}
}
