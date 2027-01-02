package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/application"
	"github.com/dewebprotocol/malt-client/internal/securefile"
)

func TestTodoCommandBoundary(t *testing.T) {
	for _, path := range []string{"auth login", "login", "app export", "app connect", "app list", "app disconnect", "todo projects", "todo board", "todo tree", "todo propose complete"} {
		cmd, rest, err := rootCmd.Find(strings.Split(path, " "))
		if err != nil || !cmd.Runnable() || len(rest) != 0 {
			t.Fatalf("missing %q", path)
		}
	}
	const id = "cf4b2a7e-0000-0000-0000-000000000000"
	for _, c := range []struct {
		path              string
		flags, args, want []string
	}{
		{"projects", nil, nil, []string{"projects"}},
		{"projects", []string{"--root="}, nil, nil},
		{"tree", []string{"--project", "one", "--root", " "}, nil, nil},
		{"tree", []string{"--project", "MALT"}, nil, []string{"tree", "--project", "MALT"}},
		{"tree", []string{"--project=--details"}, nil, []string{"tree", "--project=--details"}},
		{"tree", []string{"--details", "--project", "id:one"}, nil, []string{"tree", "--details", "--project", "id:one"}},
		{"board", []string{"--project", "daily work"}, nil, []string{"board", "--project", "daily work"}},
		{"propose complete", []string{"--project", "one", "--request", id}, []string{"a"}, []string{"propose", "complete", "--request", id, "--project", "one", "--", "a"}},
		{"propose complete", []string{"--project", "one"}, []string{"a"}, []string{"propose", "complete", "--project", "one", "--", "a"}},
		{"propose complete", []string{"--project", "one"}, []string{"-leaf"}, []string{"propose", "complete", "--project", "one", "--", "-leaf"}},
		{"board", nil, nil, nil},
		{"propose complete", []string{"--project", "one", "--request", "bad"}, []string{"a"}, nil},
		{"propose complete", []string{"--project", "one"}, []string{"../a"}, nil},
	} {
		cmd, _, err := newTodoCommand().Find(strings.Split(c.path, " "))
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.ParseFlags(c.flags); err != nil {
			t.Fatal(err)
		}
		got, err := todoArguments(cmd, c.args)
		if (err != nil) != (c.want == nil) || !slices.Equal(got, c.want) {
			t.Fatalf("%s: %q %v", c.path, got, err)
		}
	}
}

func TestAppProfileIsolation(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "profiles")
	if rows, err := listProfiles(dir); err != nil || len(rows) > 0 {
		t.Fatalf("%v %v", rows, err)
	}
	grant := filepath.Join(base, "secret-grant.json")
	if err := os.WriteFile(grant, []byte(`{"gateway":"https://example.test","bucket_id":"bucket","token":"maltro.example.secret"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := securefile.Secure(grant); err != nil {
		t.Fatal(err)
	}
	p := appProfile{appSummary: appSummary{Profile: "default", Gateway: "https://example.test", Bucket: "bucket", Root: "root", App: "studio.todo", Version: "0.0.29", ReleaseRoot: "package"}, GrantPath: grant, CatalogPath: filepath.Join(base, "catalog.json")}
	for _, bad := range []string{".", "..", "../a", "x/y", "A", "", strings.Repeat("x", 49)} {
		other := p
		other.Profile = bad
		if saveProfile(dir, other) == nil || removeProfile(dir, bad) == nil {
			t.Fatal("unsafe profile name")
		}
	}
	if err := saveProfile(dir, p); err != nil {
		t.Fatal(err)
	}
	other := p
	other.Bucket = "other"
	if err := saveProfile(dir, other); err == nil {
		t.Fatal("overwrote a connection")
	}
	got, err := loadProfile(dir, p.Profile)
	if err != nil || got != p {
		t.Fatalf("%+v %v", got, err)
	}
	data, err := os.ReadFile(profilePath(dir, p.Profile))
	if err != nil || bytes.Contains(data, []byte("maltro.")) {
		t.Fatal("profile contains a credential")
	}
	rows, err := listProfiles(dir)
	b, _ := json.Marshal(rows)
	if err != nil || len(rows) != 1 || rows[0] != p.appSummary || bytes.Contains(b, []byte("secret-grant")) || bytes.Contains(b, []byte("catalog.json")) {
		t.Fatal("listing exposes local paths or does not match the connection")
	}
	if _, err := other.project(t.Context(), "", []string{"projects"}, false); !errors.Is(err, errBinding) {
		t.Fatalf("bucket mismatch: %v", err)
	}
	other = p
	other.Gateway = "https://another.example.test"
	if _, err := other.project(t.Context(), "", []string{"projects"}, false); !errors.Is(err, errBinding) {
		t.Fatalf("service mismatch: %v", err)
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(base, "link")
		if err := os.Symlink(grant, link); err != nil {
			t.Fatal(err)
		}
		if _, err := readPrivate(link, 8192); err != errPrivateFile {
			t.Fatal("followed grant symlink")
		}
		if err := os.Chmod(grant, 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := readPrivate(grant, 8192); err != errPrivateFile {
			t.Fatal("accepted non-private grant")
		}
	}
	if err := removeProfile(dir, p.Profile); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(grant); err != nil {
		t.Fatal("removed Reader file")
	}
	if _, err := loadProfile(dir, p.Profile); err != errNoProfile {
		t.Fatal("profile was not removed")
	}
}

func TestTodoAdapterIsolation(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("Node is required only for the optional Todo adapter")
	}
	entry := filepath.Join(t.TempDir(), "malt-todo.mjs")
	t.Setenv("NODE_OPTIONS", "--invalid-option")
	t.Setenv("PRIVATE_TOKEN", "secret")
	snapshot := verifiedApp{AppSnapshot: &application.AppSnapshot{Root: "selected", Lock: json.RawMessage(`{"id":"studio.todo"}`)}, Bucket: "bucket", Complete: true}
	const script = `import fs from "node:fs"
const snapshot=JSON.parse(fs.readFileSync(0,"utf8"))
const [mode,project]=process.argv.slice(2)
if (process.env.PRIVATE_TOKEN || process.env.NODE_OPTIONS || project!=="cost $100 / *" || !snapshot.complete || snapshot.lock.id!=="studio.todo" || snapshot.token) process.exit(2)
console.log(JSON.stringify({app:"studio.todo",bucket_id:snapshot.bucket_id,root:mode==="wrong"?"another":snapshot.root}))
if(mode==="multiple")console.log("{}")
if(mode==="fail"){console.error("secret");process.exit(1)}
`
	if err := os.WriteFile(entry, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"ok", "wrong", "multiple", "fail"} {
		out, err := runTodo(t.Context(), entry, []string{mode, "cost $100 / *"}, snapshot)
		if mode == "ok" {
			if err != nil || !json.Valid(out) {
				t.Fatalf("adapter failed: %v", err)
			}
		} else if !errors.Is(err, errTodo) || len(out) != 0 {
			t.Fatal("unsafe partial output")
		}
	}
}
