package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeIgnoreRule(t *testing.T, root, name, data string) string {
	t.Helper()
	file := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func ignoreRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	return root
}

func loadTestIgnore(t *testing.T, dir string, cfg IgnoreConfig, local string) *IgnoreMatcher {
	t.Helper()
	m, err := LoadIgnore(ignoreRoot(t, dir), cfg, local)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func checkIgnore(t *testing.T, m *IgnoreMatcher, pattern string, ignored bool) IgnoreMatch {
	t.Helper()
	result, err := m.Match(strings.TrimSuffix(pattern, "/"), strings.HasSuffix(pattern, "/"))
	if err != nil || result.Ignored != ignored {
		t.Fatalf("match %q: %+v, %v, want ignored=%v", pattern, result, err, ignored)
	}
	return result
}

func TestIgnoreSourcesAndExplanation(t *testing.T) {
	dir := t.TempDir()
	global := writeIgnoreRule(t, t.TempDir(), "ignore", "*.log\n*.o\n")
	local := writeIgnoreRule(t, t.TempDir(), "override", "!a.log\n")
	writeIgnoreRule(t, dir, ".gitignore", "!a.log\n!b.log\n!c.log\n!d.log\n")
	writeIgnoreRule(t, dir, ".stignore", "a.log\nb.log\nc.log\n")
	writeIgnoreRule(t, dir, ".maltignore", "a.log\n!b.log\n")
	cfg := DefaultIgnoreConfig(global)
	m := loadTestIgnore(t, dir, cfg, local)
	cases := []struct {
		name   string
		ignore bool
		src    string
		line   int
	}{
		{"a.log", false, local, 1},
		{"b.log", false, ".maltignore", 2},
		{"c.log", true, ".stignore", 3},
		{"d.log", false, ".gitignore", 4},
		{"e.log", true, global, 1},
		{"src/file.o", true, global, 2},
		{"src/x", false, "", 0},
	}
	for _, c := range cases {
		if v := checkIgnore(t, m, c.name, c.ignore); v.Source != c.src || v.Line != c.line {
			t.Errorf("%s = %+v", c.name, v)
		}
	}
	checkIgnore(t, m, ".stignore", true)
	checkIgnore(t, m, "other/.stignore", false)
	checkIgnore(t, m, ".gitignore", false)
	checkIgnore(t, m, ".maltignore", false)
	cfg.Stignore, cfg.Gitignore, cfg.Maltignore = false, false, false
	m = loadTestIgnore(t, dir, cfg, "")
	checkIgnore(t, m, ".stignore", false)
	checkIgnore(t, m, "b.log", true)
	checkIgnore(t, m, "d.log", true)
}

func TestIgnoreDefaultsAndEmptyFile(t *testing.T) {
	dir := t.TempDir()
	m := loadTestIgnore(t, dir, DefaultIgnoreConfig(""), filepath.Join(dir, "missing"))
	for _, name := range []string{"nested/.DS_Store", "THUMBS.DB", "desktop.ini", "$RECYCLE.BIN/", "d/~$Draft.DOCX", "~$Book.xlsx", "~$slides.pptx", ".~lock.file#", "x.swp", "nested/file.swo"} {
		checkIgnore(t, m, name, true)
	}
	for _, name := range []string{"~$actual.txt", "file.bak", "file.tmp", "project/Cargo.lock", "node_modules/", ".git/", "important.docx"} {
		checkIgnore(t, m, name, false)
	}
	file := writeIgnoreRule(t, t.TempDir(), "custom", "")
	m = loadTestIgnore(t, dir, DefaultIgnoreConfig(file), "")
	checkIgnore(t, m, "~$Book.xlsx", false)
	_, err := LoadIgnore(ignoreRoot(t, dir), DefaultIgnoreConfig(file+".missing"), "")
	if err == nil {
		t.Fatal("accepted missing configured global file")
	}
}

func TestIgnoreGitPatternsAndParents(t *testing.T) {
	dir := t.TempDir()
	writeIgnoreRule(t, dir, ".gitignore", "\ufeff# comment\r\n*.log\r\n!important.log\r\n/cache/\nlogs/*.txt\nsrc/**/data[0-9].?\n\\!bang\n\\#hash\ntrail\\ \n*.dll  \ndeps/\n!deps/keep.log\nnotes/**\n")
	writeIgnoreRule(t, dir, "sub/.gitignore", "!/bar.log\n!foo.log\n/a.txt\n")
	writeIgnoreRule(t, dir, "sub/.maltignore", "*.json\n")
	m := loadTestIgnore(t, dir, DefaultIgnoreConfig(""), "")
	for _, name := range []string{"src/data1.a", "src/a/b/data9.c", "!bang", "#hash", "trail ", "nested/x.dll", "deps/keep.log", "a.log", "sub/a.txt", "sub/next/bar.log", "cache/", "cache/foo", "logs/a.txt", "notes/child", "sub/nested/new.json"} {
		checkIgnore(t, m, name, true)
	}
	if !m.CanPrune("deps") {
		t.Fatal("Git negation inside ignored directory should not prevent pruning")
	}
	for _, name := range []string{"src/dataa.b", "src/a/data9.ab", "bang", "important.log", "sub/foo.log", "sub/bar.log", "sub/next/foo.log", "sub/cache/", "cache", "sub/logs/a.txt", "notes/", "new.json", "sub/next/a.txt"} {
		checkIgnore(t, m, name, false)
	}
}

func TestIgnoreSyncthingFirstMatchAndIncludes(t *testing.T) {
	dir := t.TempDir()
	writeIgnoreRule(t, dir, ".stignore", "//comment\n#escape=\\\n/skip\n!keep\n#include rules/top\n*.log\n!later.log\n*2\nassets/\n(?i){red,blue}.png\n(?i)(?d)thumb.tmp\nte**ne\n\\{literal\\}\n")
	writeIgnoreRule(t, dir, "rules/top", "#include nested\n")
	writeIgnoreRule(t, dir, "rules/nested", "!/first.log\n")
	m := loadTestIgnore(t, dir, DefaultIgnoreConfig(""), "")
	for _, name := range []string{"skip/", "skip/keep", "folder2/", "folder2/x", "sub/first.log", "later.log", "assets/file", "d/BLUE.png", "Red.PNG", "THUMB.tmp", "tele/sub/phone", "{literal}"} {
		checkIgnore(t, m, name, true)
	}
	checkIgnore(t, m, "folder2/keep", false)
	checkIgnore(t, m, "assets/", false)
	checkIgnore(t, m, "nested/skip/", false)
	v := checkIgnore(t, m, "first.log", false)
	if v.Source != "rules/nested" || v.Pattern != "!/first.log" {
		t.Errorf("source: %+v", v)
	}
	if w := m.Warnings(); len(w) != 1 || !strings.Contains(w[0], "(?d)") {
		t.Fatalf("warnings: %v", w)
	}
	if !m.CanPrune("skip") || m.CanPrune("folder2") {
		t.Error("did not respect earlier exception")
	}
}

func TestIgnoreMaltIncludesAndDigest(t *testing.T) {
	dir := t.TempDir()
	writeIgnoreRule(t, dir, ".gitignore", "vendor/\n")
	writeIgnoreRule(t, dir, ".maltignore", "#include .rules\n")
	writeIgnoreRule(t, dir, ".rules", "!vendor/keep\n")
	writeIgnoreRule(t, dir, "a/.maltignore", "(?i)/test\n")
	writeIgnoreRule(t, dir, "b/.gitignore", "*.o\n")
	cfg := DefaultIgnoreConfig("")
	a := loadTestIgnore(t, dir, cfg, "")
	checkIgnore(t, a, "a/TEST", true)
	checkIgnore(t, a, "b/app.o", true)
	checkIgnore(t, a, "no/rules/", false)
	checkIgnore(t, a, "vendor/", true)
	if a.CanPrune("vendor") {
		t.Fatal("higher tier may re-include child")
	}
	checkIgnore(t, a, "vendor/keep", false)
	checkIgnore(t, a, "vendor/file", true)
	b := loadTestIgnore(t, dir, cfg, "")
	checkIgnore(t, b, "b/", false)
	checkIgnore(t, b, "a/", false)
	if a.Digest() != b.Digest() {
		t.Fatal("traversal order or unused directory changed digest")
	}
	writeIgnoreRule(t, dir, ".rules", "vendor/\n")
	c := loadTestIgnore(t, dir, cfg, "")
	checkIgnore(t, c, "a/", false)
	checkIgnore(t, c, "b/", false)
	if c.Digest() == b.Digest() {
		t.Fatal("changed include did not alter digest")
	}
	checkIgnore(t, c, "vendor/", true)
	if !c.CanPrune("vendor") {
		t.Fatal("fully excluded subtree was not prunable")
	}
}

func TestIgnoreRejectsUnsafeRules(t *testing.T) {
	for _, data := range []string{"#include /tmp/other", "#include ../other", "#include a/../../b", "#include .stignore", "#include absent", "#include rules\n#include rules", "[a-z", "a\x00b", "\xff"} {
		t.Run(data, func(t *testing.T) {
			dir := t.TempDir()
			writeIgnoreRule(t, dir, ".stignore", data)
			writeIgnoreRule(t, dir, "rules", "ignored")
			if _, err := LoadIgnore(ignoreRoot(t, dir), DefaultIgnoreConfig(""), ""); err == nil {
				t.Fatalf("accepted %q", data)
			}
		})
	}
}

func TestIgnoreRefusesSymlinkInclude(t *testing.T) {
	dir := t.TempDir()
	writeIgnoreRule(t, dir, ".maltignore", "#include link/file")
	writeIgnoreRule(t, dir, "real/file", "*.key")
	if err := os.Symlink("real", filepath.Join(dir, "link")); err != nil {
		t.Skip(err)
	}
	if _, err := LoadIgnore(ignoreRoot(t, dir), DefaultIgnoreConfig(""), ""); err == nil {
		t.Fatal("followed symlink")
	}
}

func TestIgnoreNestedRulesInsidePartiallySelectedDirectory(t *testing.T) {
	dir := t.TempDir()
	writeIgnoreRule(t, dir, ".gitignore", "build/\n")
	writeIgnoreRule(t, dir, ".maltignore", "!build/*.txt\n")
	writeIgnoreRule(t, dir, "build/.maltignore", "private.txt\n")
	cfg := DefaultIgnoreConfig("")
	m := loadTestIgnore(t, dir, cfg, "")
	checkIgnore(t, m, "build/", true)
	checkIgnore(t, m, "build/public.txt", false)
	if match := checkIgnore(t, m, "build/private.txt", true); match.Source != "build/.maltignore" {
		t.Fatalf("nested exclusion not applied: %+v", match)
	}
	writeIgnoreRule(t, dir, "build/.maltignore", "")
	updated := loadTestIgnore(t, dir, cfg, "")
	checkIgnore(t, updated, "build/private.txt", false)
	if m.Digest() == updated.Digest() {
		t.Fatal("edit to a nested exception missed by rule approval")
	}
}
