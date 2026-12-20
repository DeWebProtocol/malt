package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/policy"
)

func TestWorkspacePoliciesAreLocalAndExplicit(t *testing.T) {
	previous := cfgFile
	t.Cleanup(func() { cfgFile = previous })
	dir := t.TempDir()
	cfgFile = filepath.Join(dir, "config.json")
	cfg, err := config.Default()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backup.PlansPath = filepath.Join(dir, "plans.json")
	cfg.Workspace.Sync.Profiles = map[string]policy.Definition{
		"photos": {Base: policy.Backup, Options: policy.Options{Interval: "6h"}},
	}
	if err := config.Write(cfgFile, cfg); err != nil {
		t.Fatal(err)
	}
	store, err := configuredPlanStore()
	if err != nil {
		t.Fatal(err)
	}
	plan, _, err := store.Bind(backup.BindRequest{BucketID: "bucket-a", BucketName: "docs", Branch: "main", BindingName: "Docs", Source: t.TempDir(), PathName: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	type view struct {
		Policy  policy.Profile
		Enabled bool
	}
	run := func(wantOK bool, action string, args ...string) view {
		t.Helper()
		cmd := newWorkspaceCommand()
		cmd.SetArgs(append([]string{"policy", action, plan.ID}, args...))
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err := cmd.ExecuteContext(t.Context())
		if (err == nil) != wantOK {
			t.Fatalf("%s %v: %v", action, args, err)
		}
		var result view
		if wantOK {
			if err = json.Unmarshal(output.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	if got := run(true, "show"); got.Enabled {
		t.Fatalf("unexpected automation %+v", got)
	}
	got := run(true, "set", "--profile", "photos", "--debounce", "3s", "--enable")
	if got.Policy.Period() != 6*time.Hour || got.Policy.Debounce != "3s" || !got.Enabled {
		t.Fatal(got)
	}
	cfg.Workspace.Sync.Profiles["photos"] = policy.Definition{Base: policy.Backup, Options: policy.Options{Interval: "2h"}}
	if err := config.Write(cfgFile, cfg); err != nil {
		t.Fatal(err)
	}
	if got := run(true, "show"); got.Policy.Period() != 2*time.Hour || got.Policy.Debounce != "3s" {
		t.Fatal(got)
	}
	run(false, "set", "--profile", "git-like", "--enable")
	run(false, "set", "--profile", "mirror", "--commit", "on-stable", "--push", "on-commit")
	if got := run(true, "show"); got.Policy.Name != "photos" || !got.Enabled {
		t.Fatal("invalid override was persisted")
	}
	run(true, "set", "--profile", "mirror", "--enable")
	if _, err = store.SetSchedule(plan.ID, backup.Schedule{Every: time.Minute, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if got := run(true, "show"); got.Policy.CanPublish() || got.Policy.Period() != time.Minute {
		t.Fatal(got)
	}
	if got := run(true, "set", "--profile", "git-like"); got.Enabled || got.Policy.Automatic() {
		t.Fatal(got)
	}
}
