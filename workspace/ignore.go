package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

// IgnoreConfig selects the sources used for new files in one working tree.
// The caller protects runtime state and decides which paths are already tracked.
type IgnoreConfig struct {
	GlobalFile string `json:"global_file"`
	Gitignore  bool   `json:"gitignore"`
	Stignore   bool   `json:"stignore"`
	Maltignore bool   `json:"maltignore"`
}

func DefaultIgnoreConfig(globalFile string) IgnoreConfig {
	return IgnoreConfig{GlobalFile: globalFile, Gitignore: true, Stignore: true, Maltignore: true}
}

// DefaultIgnoreRules seeds a new editable global file. An existing empty file
// intentionally opts out. Keep recoverable backups and dependency locks.
const DefaultIgnoreRules = `# macOS
.DS_Store
.AppleDouble

# Windows
(?i)Thumbs.db
(?i)desktop.ini
(?i)$RECYCLE.BIN/

# Microsoft Office and LibreOffice
(?i)~$*.doc
(?i)~$*.docx
(?i)~$*.docm
(?i)~$*.xls
(?i)~$*.xlsx
(?i)~$*.xlsm
(?i)~$*.xlsb
(?i)~$*.ppt
(?i)~$*.pptx
(?i)~$*.pptm
.~lock.*#

# Vim
*.swp
*.swo
`

// IgnoreMatch explains a decision. An inclusion has Ignored=false and a
// source. An unmatched path has the zero value.
type IgnoreMatch struct {
	Ignored bool   `json:"ignored"`
	Source  string `json:"source,omitempty"`
	Pattern string `json:"pattern,omitempty"`
	Line    int    `json:"line,omitempty"`
}

type ignoreTier int

const (
	localTier ignoreTier = iota
	maltTier
	stTier
	gitTier
	globalTier
	tierCount
)

type ignoreDecision struct {
	IgnoreMatch
	tier  ignoreTier
	prune bool
}

type ignoreDirectory struct {
	parent   *ignoreDirectory
	prefix   string
	decision ignoreDecision
	rules    [tierCount][]ignoreRule
}

// IgnoreMatcher belongs to one scan. It caches directory decisions and
// reads each nested ruleset once. The caller owns root until the scan ends.
type IgnoreMatcher struct {
	mu       sync.Mutex
	root     *os.Root
	cfg      IgnoreConfig
	dirs     map[string]*ignoreDirectory
	files    map[string][sha256.Size]byte
	warnings []string
	bytes    int64
	patterns int
}

// LoadIgnore prepares the root rules. The optional local override and global
// rules are trusted configuration paths outside the synchronized directory.
func LoadIgnore(root *os.Root, cfg IgnoreConfig, localFile string) (*IgnoreMatcher, error) {
	if root == nil {
		return nil, fmt.Errorf("ignore rules require a pinned working tree")
	}
	top := &ignoreDirectory{}
	m := &IgnoreMatcher{root: root, cfg: cfg, dirs: map[string]*ignoreDirectory{"": top}, files: make(map[string][sha256.Size]byte)}
	if err := m.loadGlobal(top); err != nil {
		return nil, err
	}
	if localFile != "" {
		if err := m.load(top, localTier, localFile, true); err != nil {
			return nil, err
		}
	}
	if cfg.Stignore {
		if err := m.load(top, stTier, ".stignore", true); err != nil {
			return nil, err
		}
	}
	if err := m.loadDirectory(top); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *IgnoreMatcher) loadGlobal(dir *ignoreDirectory) error {
	file := m.cfg.GlobalFile
	if file == "" {
		return m.defaults(dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if strings.HasPrefix(filepath.ToSlash(file), "~/") {
		file = filepath.Join(home, file[2:])
	}
	optional := filepath.Clean(file) == filepath.Join(home, ".malt-client", "ignore")
	if err := m.load(dir, globalTier, file, optional); err != nil {
		return err
	}
	if _, ok := m.files["global"]; !ok {
		return m.defaults(dir)
	}
	return nil
}

func (m *IgnoreMatcher) defaults(dir *ignoreDirectory) error {
	m.files["global"] = sha256.Sum256([]byte(DefaultIgnoreRules))
	return m.parse(dir, globalTier, "defaults", DefaultIgnoreRules, nil, 0)
}

func (m *IgnoreMatcher) loadDirectory(d *ignoreDirectory) error {
	// If an exception keeps an excluded subtree open, more specific
	// rules above the excluding tier still apply inside that subtree.
	limit := tierCount
	if d.decision.Ignored {
		if d.decision.prune {
			return nil
		}
		limit = d.decision.tier
	}
	if m.cfg.Maltignore && maltTier < limit {
		if err := m.load(d, maltTier, d.prefix+".maltignore", true); err != nil {
			return err
		}
	}
	if m.cfg.Gitignore && gitTier < limit {
		if err := m.load(d, gitTier, d.prefix+".gitignore", true); err != nil {
			return err
		}
	}
	return nil
}

// Digest includes only consulted rule files and settings, independent of
// traversal order. Read it after matching all directories of the scan.
func (m *IgnoreMatcher) Digest() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, _ := json.Marshal(struct {
		Config IgnoreConfig
		Files  map[string][sha256.Size]byte
	}{m.cfg, m.files})
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func (m *IgnoreMatcher) Warnings() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.warnings...)
}

// Match accepts slash-separated paths relative to the binding. Directory
// matches also load their nested rules for subsequent matches. A normal walk
// and an explanation of a single path resolve the same ancestor decisions.
func (m *IgnoreMatcher) Match(name string, dir bool) (IgnoreMatch, error) {
	if (name == "" || name == ".") && dir {
		return IgnoreMatch{}, nil
	}
	if !fs.ValidPath(name) || name == "." || strings.ContainsRune(name, 0) {
		return IgnoreMatch{}, fmt.Errorf("invalid workspace path %q", name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if dir {
		d, err := m.directory(name)
		if err != nil {
			return IgnoreMatch{}, err
		}
		return d.decision.IgnoreMatch, nil
	}
	if m.cfg.Stignore && sameRuleName(name, ".stignore") {
		return IgnoreMatch{Ignored: true, Source: ".stignore", Pattern: "/.stignore"}, nil
	}
	d, err := m.directory(path.Dir(name))
	if err != nil {
		return IgnoreMatch{}, err
	}
	return resolveIgnore(d, name, false).IgnoreMatch, nil
}

// CanPrune is a conservative hint after a directory Match. A directory
// containing previously tracked paths must still be visited by the caller.
func (m *IgnoreMatcher) CanPrune(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.dirs[name]
	return d != nil && d.decision.Ignored && d.decision.prune
}

func (m *IgnoreMatcher) directory(name string) (*ignoreDirectory, error) {
	if name == "." {
		return m.dirs[""], nil
	}
	if d := m.dirs[name]; d != nil {
		return d, nil
	}
	parent, err := m.directory(path.Dir(name))
	if err != nil {
		return nil, err
	}
	d := &ignoreDirectory{parent: parent, prefix: name + "/", decision: resolveIgnore(parent, name, true)}
	if err := m.loadDirectory(d); err != nil {
		return nil, err
	}
	m.dirs[name] = d
	return d, nil
}

// Rules are already in precedence order within each file. A Git-style
// exclusion of a parent stops that tier, but an explicit inclusion from a
// higher tier can still reach a child. Syncthing uses first-match order
// and allows a prior exception to rescue a descendant.
func resolveIgnore(d *ignoreDirectory, name string, dir bool) ignoreDecision {
	prune := true
	for tier := localTier; tier < tierCount; tier++ {
		if d.decision.Ignored && d.decision.tier == tier && tier != stTier {
			return d.decision
		}
		// A negation in the same Git-style tier cannot reopen an
		// excluded parent. Syncthing exceptions can, if listed first.
		hasException := false
		for scope := d; scope != nil; scope = scope.parent {
			for _, r := range scope.rules[tier] {
				if !r.Ignored {
					hasException = true
				}
				if (!r.dirOnly || dir) && r.match.MatchString(name[len(scope.prefix):]) {
					return ignoreDecision{IgnoreMatch: r.IgnoreMatch, tier: tier, prune: prune && (tier != stTier || !hasException)}
				}
			}
		}
		prune = prune && !hasException
	}
	return ignoreDecision{}
}

// HasProjectRules reports whether the scan consulted rules from the
// working tree. A first restore can require approval for such rules.
func (m *IgnoreMatcher) HasProjectRules() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key := range m.files {
		if strings.HasPrefix(key, "project/") {
			return true
		}
	}
	return false
}
