package backup

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestMergePlaintextTreesMergesIndependentChangesAndPreservesNames(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "base")
	local := filepath.Join(root, "local")
	remote := filepath.Join(root, "remote")
	destination := filepath.Join(root, "merged")
	writeMergeTree(t, base, map[string]string{
		"shared.txt":   "base",
		"report.local": "unchanged",
	})
	writeMergeTree(t, local, map[string]string{
		"shared.txt":     "base",
		"report.local":   "local edit",
		"local-only.txt": "local",
	})
	writeMergeTree(t, remote, map[string]string{
		"shared.txt":      "remote edit",
		"report.local":    "unchanged",
		"remote-only.txt": "remote",
	})
	conflicts, err := mergePlaintextTrees(context.Background(), base, local, remote, destination)
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 0 {
		t.Fatalf("conflicts = %#v", conflicts)
	}
	for path, want := range map[string]string{
		"shared.txt": "remote edit", "report.local": "local edit",
		"local-only.txt": "local", "remote-only.txt": "remote",
	} {
		body, err := os.ReadFile(filepath.Join(destination, path))
		if err != nil || string(body) != want {
			t.Fatalf("%s = %q, %v; want %q", path, body, err, want)
		}
	}
}

func TestMergePlaintextTreesReportsSamePathConflictWithoutPartialInstall(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "base")
	local := filepath.Join(root, "local")
	remote := filepath.Join(root, "remote")
	destination := filepath.Join(root, "merged")
	writeMergeTree(t, base, map[string]string{"same.txt": "base"})
	writeMergeTree(t, local, map[string]string{"same.txt": "local"})
	writeMergeTree(t, remote, map[string]string{"same.txt": "remote"})
	conflicts, err := mergePlaintextTrees(context.Background(), base, local, remote, destination)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(conflicts, []string{"same.txt"}) {
		t.Fatalf("conflicts = %#v", conflicts)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("conflicted merge created destination: %v", err)
	}
}

func writeMergeTree(t *testing.T, root string, values map[string]string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for relative, body := range values {
		target := filepath.Join(root, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMergeForResolutionPreservesIndependentEdits(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		base, local, remote, want map[string]string
		conflicts                 []string
	}{
		{
			name:      "same file, local deletion and independent changes",
			base:      map[string]string{"same": "base", "deleted": "base", "remote-removes": "base"},
			local:     map[string]string{"same": "mine", "remote-removes": "base", "local-only": "new"},
			remote:    map[string]string{"same": "theirs", "deleted": "theirs", "remote-only": "new"},
			want:      map[string]string{"same": "mine", "local-only": "new", "remote-only": "new"},
			conflicts: []string{"deleted", "same"},
		},
		{
			name:      "local directory deletion and new remote child",
			base:      map[string]string{"dir/old": "base"},
			local:     map[string]string{"local-only": "new"},
			remote:    map[string]string{"dir/old": "base", "dir/nested/new": "new", "remote-only": "new"},
			want:      map[string]string{"local-only": "new", "remote-only": "new"},
			conflicts: []string{"dir"},
		},
		{
			name:      "remote directory deletion keeps complete local subtree",
			base:      map[string]string{"dir/old": "base", "dir/nested/sibling": "sibling"},
			local:     map[string]string{"dir/old": "base", "dir/nested/sibling": "sibling", "dir/nested/new": "mine"},
			remote:    map[string]string{"remote-only": "new"},
			want:      map[string]string{"dir/old": "base", "dir/nested/sibling": "sibling", "dir/nested/new": "mine", "remote-only": "new"},
			conflicts: []string{"dir"},
		},
		{
			name:      "local type change and modified remote child",
			base:      map[string]string{"dir/sub/file": "base"},
			local:     map[string]string{"dir": "replacement"},
			remote:    map[string]string{"dir/sub/file": "remote", "remote-only": "new"},
			want:      map[string]string{"dir": "replacement", "remote-only": "new"},
			conflicts: []string{"dir"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			base, local, remote := filepath.Join(root, "base"), filepath.Join(root, "local"), filepath.Join(root, "remote")
			writeMergeTree(t, base, tc.base)
			writeMergeTree(t, local, tc.local)
			writeMergeTree(t, remote, tc.remote)
			destination := filepath.Join(root, "merged")
			conflicts, err := mergePlaintextTrees(t.Context(), base, local, remote, destination)
			if err != nil || !reflect.DeepEqual(conflicts, tc.conflicts) {
				t.Fatalf("automatic merge conflicts=%v err=%v", conflicts, err)
			}
			if _, err := os.Lstat(destination); !os.IsNotExist(err) {
				t.Fatalf("automatic merge created a partial tree: %v", err)
			}
			conflicts, err = mergeForResolution(t.Context(), base, local, remote, destination)
			if err != nil || !reflect.DeepEqual(conflicts, tc.conflicts) {
				t.Fatalf("resolution conflicts=%v err=%v", conflicts, err)
			}
			expected := filepath.Join(root, "expected")
			writeMergeTree(t, expected, tc.want)
			match, err := (&PlanService{}).sameWorkingTree(t.Context(), expected, destination)
			if err != nil || !match {
				t.Fatalf("unexpected resolution tree, match=%v err=%v", match, err)
			}
		})
	}
}
