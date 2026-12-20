package runtime

import (
	"errors"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/policy"
)

func TestOpenWorkspaceReloadsPlanPolicy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfg, err := config.Default()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Gateway.BaseURL = "https://gateway.invalid"
	cfg.Gateway.APIKey = "fixture"
	services, err := NewServices("")
	if err != nil {
		t.Fatal(err)
	}
	if err = config.Write(services.ConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	store, err := services.PlanStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	plan, _, err := store.Bind(backup.BindRequest{PlanName: "books", BucketID: "books", Branch: "main", Source: t.TempDir(), Layout: "flat-v1"})
	if err != nil {
		t.Fatal(err)
	}

	for _, profile := range []string{policy.Mirror, policy.GitLike} {
		if _, err = store.SetPolicy(plan.ID, cfg.Workspace.Sync, profile, policy.Options{}, false); err != nil {
			t.Fatal(err)
		}
		ws, err := services.OpenWorkspace(plan.ID)
		if err != nil {
			t.Fatal(err)
		}
		if ws.Policy().Name != profile {
			t.Fatalf("policy=%+v, want %s", ws.Policy(), profile)
		}
		switch profile {
		case policy.Mirror:
			if _, err = ws.CreateBranch(t.Context(), "notes", "first"); !errors.Is(err, policy.ErrForbidden) {
				t.Fatalf("mirror branch: %v", err)
			}
		case policy.GitLike:
			if _, err = ws.CreateBranch(t.Context(), "notes", ""); err == nil || !strings.Contains(err.Error(), "exact commit ID") {
				t.Fatalf("implicit head: %v", err)
			}
			if _, err = store.SetPolicy(plan.ID, cfg.Workspace.Sync, policy.Mirror, policy.Options{}, true); err != nil {
				t.Fatal(err)
			}
			if _, err = ws.Backup(t.Context(), "queued"); !errors.Is(err, policy.ErrForbidden) {
				t.Fatalf("stale backup: %v", err)
			}
			if _, err = ws.CreateBranch(t.Context(), "notes", "stale"); !errors.Is(err, policy.ErrForbidden) {
				t.Fatalf("stale branch: %v", err)
			}
			updated, err := services.OpenWorkspace(plan.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer updated.Close()
			if !updated.Policy().Enabled || updated.Policy().Debounce != cfg.Workspace.Watch.Debounce {
				t.Fatalf("missing effective settings: %+v", updated.Policy())
			}
		}
		if err = ws.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
