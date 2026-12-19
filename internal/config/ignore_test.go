package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/workspace"
)

func TestIgnoreConfigDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Workspace.Ignore != workspace.DefaultIgnoreConfig(filepath.Join(home, ".malt-client", "ignore")) || cfg.Workspace.Watch != workspace.DefaultWatchConfig() {
		t.Fatalf("unexpected defaults %+v", cfg.Workspace)
	}
	raw := `{"workspace":{"ignore":{"global_file":"~/.my-ignore","gitignore":false},"watch":{"debounce":"5s"},"sync":{"defaults":{"debounce":"1s"},"profiles":{"photos":{"base":"backup","interval":"6h"}}}}}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := workspace.DefaultIgnoreConfig(filepath.Join(home, ".my-ignore"))
	want.Gitignore = false
	timing := workspace.DefaultWatchConfig()
	timing.Debounce = "5s"
	if loaded.Workspace.Ignore != want || loaded.Workspace.Watch != timing {
		t.Fatalf("lost partial settings %+v", loaded.Workspace)
	}
	if loaded.Workspace.Sync.Profiles["photos"].Interval != "6h" || loaded.Workspace.Sync.Defaults.Debounce != "1s" {
		t.Fatal("sync preferences were not loaded")
	}
	loaded.Workspace.Ignore.Stignore = false
	loaded.Workspace.Ignore.Maltignore = false
	if err := Write(path, loaded); err != nil {
		t.Fatal(err)
	}
	again, err := Load(path)
	if err != nil || !reflect.DeepEqual(again.Workspace, loaded.Workspace) {
		t.Fatalf("round-trip changed settings %#v, %v", again, err)
	}
	for _, raw := range []string{
		`{"workspace":{"ignore":{"global_file":"relative"}}}`,
		`{"workspace":{"sync":{"profiles":{"photos":{"base":"bad"}}}}}`,
		`{"workspace":{"sync":{"defaults":{"pull":"sometimes"}}}}`,
		`{"workspace":{"watch":{"debounce":"-1s"}}}`,
		`{"workspace":{"watch":{"stability_checks":-1}}}`,
		`{"workspace":{"watch":{"stability_interval":"0s"}}}`,
	} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "workspace.") {
			t.Fatalf("invalid policy %s: %v", raw, err)
		}
	}
}

func TestIgnoreDefaultsPreserveUserRules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config", "ignore")
	if err := InstallIgnoreDefaults(path, false); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("rules %q, err %v", got, err)
		}
	}
	check(workspace.DefaultIgnoreRules)
	for _, user := range []string{"", "*.local\n"} {
		if err := os.WriteFile(path, []byte(user), 0600); err != nil {
			t.Fatal(err)
		}
		if err := InstallIgnoreDefaults(path, false); err != nil {
			t.Fatal(err)
		}
		check(user)
	}
	if err := InstallIgnoreDefaults(path, true); err != nil {
		t.Fatal(err)
	}
	check(workspace.DefaultIgnoreRules)
	if err := InstallIgnoreDefaults(filepath.Dir(path), true); err == nil {
		t.Fatal("reset accepted a directory")
	}
}
