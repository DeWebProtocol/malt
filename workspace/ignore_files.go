package workspace

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"
)

// Bound the work and memory that even a large tree of nested rule files can
// consume. A failed load stops the scan, never silently widening uploads.
const (
	maxIgnoreBytes = 8 << 20
	maxIgnoreRules = 32768
	maxIgnoreDepth = 32
	maxIgnoreLine  = 8192
)

func sameRuleName(a, b string) bool {
	return a == b || (runtime.GOOS == "windows" || runtime.GOOS == "darwin") && strings.EqualFold(a, b)
}

func (m *IgnoreMatcher) load(dir *ignoreDirectory, tier ignoreTier, name string, optional bool) error {
	err := m.readRules(dir, tier, name, optional, make(map[string]bool), 0)
	if err == nil && tier != stTier {
		slices.Reverse(dir.rules[tier])
	}
	return err
}

func (m *IgnoreMatcher) readRules(dir *ignoreDirectory, tier ignoreTier, name string, optional bool, seen map[string]bool, depth int) error {
	if depth > maxIgnoreDepth {
		return fmt.Errorf("ignore includes exceed %d levels", maxIgnoreDepth)
	}
	key := name
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		key = strings.ToLower(key)
	}
	if seen[key] {
		return fmt.Errorf("duplicate or circular ignore include %q", name)
	}
	seen[key] = true
	var root *os.Root
	switch tier {
	case globalTier:
		key = "global"
	case localTier:
		key = "local"
	default:
		root = m.root
		key = "project/" + name
	}
	data, err := readIgnoreFile(root, name, maxIgnoreBytes-m.bytes)
	if err != nil {
		if optional && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("load ignore rules %q: %w", name, err)
	}
	sum := sha256.Sum256(data)
	if previous, ok := m.files[key]; ok && previous != sum {
		return fmt.Errorf("ignore rules changed while scanning %q", name)
	}
	m.files[key] = sum
	m.bytes += int64(len(data))
	return m.parse(dir, tier, name, strings.TrimPrefix(string(data), "\ufeff"), seen, depth)
}

// All project files, including #include targets, are opened under the same
// pinned binding root. Do not follow symlinks even within the tree.
func readIgnoreFile(root *os.Root, name string, maxBytes int64) ([]byte, error) {
	stat, open := os.Lstat, os.Open
	if root != nil {
		if _, err := filepath.Localize(name); err != nil {
			return nil, err
		}
		stat, open = root.Lstat, root.Open
	}
	info, err := stat(name)
	if err != nil {
		return nil, err
	}
	// Most directories have no rule file. Check the parent chain
	// only when a file is present and about to be read.
	if root != nil {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			info, err := stat(parent)
			if err != nil {
				return nil, err
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("ignore source parent %q is not a real directory", parent)
			}
		}
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("ignore source must be a regular file")
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("ignore rules exceed %d bytes", maxIgnoreBytes)
	}
	f, err := open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, current) || !current.Mode().IsRegular() {
		return nil, fmt.Errorf("ignore file changed during open")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("ignore rules exceed %d bytes", maxIgnoreBytes)
	}
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != after.Size() || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return nil, fmt.Errorf("ignore file changed during read")
	}
	if !utf8.Valid(data) || slices.Contains(data, byte(0)) {
		return nil, fmt.Errorf("ignore file must contain UTF-8 text")
	}
	return data, nil
}

func (m *IgnoreMatcher) parse(dir *ignoreDirectory, tier ignoreTier, name, data string, seen map[string]bool, depth int) error {
	syncthing := tier == stTier
	escape := '\\'
	if syncthing && runtime.GOOS == "windows" {
		escape = '|'
	}
	header := true
	line := 0
	for raw := range strings.SplitSeq(data, "\n") {
		line++
		raw = strings.TrimSuffix(raw, "\r")
		if len(raw) > maxIgnoreLine {
			return fmt.Errorf("%s:%d: ignore pattern too long", name, line)
		}
		if syncthing {
			raw = strings.TrimSpace(raw)
			if strings.HasPrefix(raw, "//") {
				continue
			}
			if strings.HasPrefix(raw, "#escape=") {
				value := []rune(strings.TrimPrefix(raw, "#escape="))
				if !header || len(value) != 1 || value[0] == '/' {
					return fmt.Errorf("%s:%d: invalid #escape directive", name, line)
				}
				escape = value[0]
				continue
			}
		} else {
			raw = trimIgnoreSpaces(raw)
		}
		if raw == "" {
			continue
		}
		if tier != gitTier && (strings.HasPrefix(raw, "#include ") || strings.HasPrefix(raw, "#include\t")) {
			header = false
			target := filepath.ToSlash(strings.TrimSpace(raw[len("#include"):]))
			if (tier != maltTier && tier != stTier) || !fs.ValidPath(target) || target == "." || strings.ContainsAny(target, ":\\") {
				return fmt.Errorf("%s:%d: #include requires a relative path inside the workspace", name, line)
			}
			// Includes are resolved relative to the including file, but their
			// patterns retain the base of the top-level ruleset.
			if err := m.readRules(dir, tier, path.Join(path.Dir(name), target), false, seen, depth+1); err != nil {
				return fmt.Errorf("%s:%d: %w", name, line, err)
			}
			continue
		}
		if !syncthing && strings.HasPrefix(raw, "#") {
			continue
		}
		header = false
		rule, del, err := compileIgnore(raw, tier, escape)
		if err != nil {
			return fmt.Errorf("%s:%d: %w", name, line, err)
		}
		if rule.match == nil {
			continue
		}
		if del {
			m.warnings = append(m.warnings, fmt.Sprintf("%s:%d: (?d) excludes paths only. MALT never deletes ignored files.", name, line))
		}
		m.patterns++
		if m.patterns > maxIgnoreRules {
			return fmt.Errorf("ignore rules exceed %d patterns", maxIgnoreRules)
		}
		rule.Pattern, rule.Source, rule.Line = raw, name, line
		dir.rules[tier] = append(dir.rules[tier], rule)
	}
	return nil
}

func trimIgnoreSpaces(s string) string {
	for len(s) > 0 && s[len(s)-1] == ' ' {
		pos := len(s) - 2
		for pos >= 0 && s[pos] == '\\' {
			pos--
		}
		if (len(s)-2-pos)%2 == 1 {
			break
		}
		s = s[:len(s)-1]
	}
	return s
}
