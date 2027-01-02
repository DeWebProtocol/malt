package application

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/dewebprotocol/malt-client/internal/strictjson"
	"github.com/dewebprotocol/malt-client/unixfs"
	model "github.com/dewebprotocol/malt-client/unixfs/model"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/ipfs/go-cid"
)

// AppSnapshot is a complete projection of a Studio store instance's declared
// data directory. It does not assert a publisher, a branch or freshness.
type AppSnapshot struct {
	Root    string                     `json:"root"`
	Lock    json.RawMessage            `json:"lock"`
	Records map[string]json.RawMessage `json:"records"`
}

const (
	recordLimit = 64 << 10
	recordCount = 512
	dataLimit   = 4 << 20
)

var appName = regexp.MustCompile("^[a-z0-9_-]{1,64}$")
var (
	storeID      = regexp.MustCompile("^[a-z][a-z0-9-]*([.][a-z][a-z0-9-]*)+$")
	storeVersion = regexp.MustCompile("^(0|[1-9][0-9]*)([.](0|[1-9][0-9]*)){2}$")
	storeRoot    = regexp.MustCompile("^b[a-z2-7]{15,127}$")
)

func validReleaseRoot(value string) bool {
	if !storeRoot.MatchString(value) {
		return false
	}
	root, err := cid.Decode(value)
	if err != nil || root.String() != value {
		return false
	}
	d, _, err := maltcid.ParseRoot(root)
	return err == nil && d.Layout == maltcid.Map && d.DerivationProfile == uint8(derivation.SHA256) && d.Profile == maltcid.KZG4096
}

var ErrIncompleteApp = errors.New("invalid or incomplete Studio data")

// ExportApp reads one caller-selected Root. The Reader verifies each directory
// manifest and every file binding. A missing response is never an empty folder.
func ExportApp(ctx context.Context, reader unixfs.Reader, root cid.Cid) (*AppSnapshot, error) {
	if !root.Defined() || reader == nil {
		return nil, ErrIncompleteApp
	}
	read := func(path string) (json.RawMessage, error) {
		r, err := reader.ReadFileRange(ctx, root, path, 0, recordLimit+1)
		if err != nil {
			return nil, err
		}
		if r == nil || len(r.Body) > recordLimit || r.TotalSize != uint64(len(r.Body)) || strictjson.ValidateUnicode(r.Body) != nil || strictjson.RejectDuplicateKeys(r.Body) != nil {
			return nil, ErrIncompleteApp
		}
		return r.Body, nil
	}
	top, err := reader.Stat(ctx, root, "")
	if err != nil {
		return nil, err
	}
	if top == nil || top.Kind != unixfs.StagedKindDirectory {
		return nil, ErrIncompleteApp
	}
	var lock, data bool
	for _, e := range top.Entries {
		switch e.Name {
		case "app.json":
			if lock || e.Type != model.DirectoryEntryTypeFile {
				return nil, ErrIncompleteApp
			}
			lock = true
		case "data":
			if data || e.Type != model.DirectoryEntryTypeDir {
				return nil, ErrIncompleteApp
			}
			data = true
		}
	}
	if !lock {
		return nil, ErrIncompleteApp
	}
	raw, err := read("app.json")
	if err != nil {
		return nil, err
	}
	var fields map[string]string
	if len(raw) > 1024 || json.Unmarshal(raw, &fields) != nil || len(fields) != 3 || len(fields["id"]) > 96 ||
		!storeID.MatchString(fields["id"]) || len(fields["version"]) > 32 ||
		!storeVersion.MatchString(fields["version"]) || !validReleaseRoot(fields["root"]) {
		return nil, ErrIncompleteApp
	}
	out := &AppSnapshot{Root: root.String(), Lock: raw, Records: map[string]json.RawMessage{}}
	if !data {
		return out, nil
	}
	total := 0
	queue := []string{""}
	for i := 0; i < len(queue); i++ {
		prefix := queue[i]
		dir, err := reader.Stat(ctx, root, strings.TrimSuffix("data/"+prefix, "/"))
		if err != nil {
			return nil, err
		}
		if dir == nil || dir.Kind != unixfs.StagedKindDirectory {
			return nil, ErrIncompleteApp
		}
		seen := map[string]bool{}
		for _, e := range dir.Entries {
			if seen[e.Name] {
				return nil, ErrIncompleteApp
			}
			seen[e.Name] = true
			rel := prefix + e.Name
			switch e.Type {
			case model.DirectoryEntryTypeDir:
				if !appName.MatchString(e.Name) || strings.Count(prefix, "/") >= 3 || len(queue) > 3*recordCount {
					return nil, ErrIncompleteApp
				}
				queue = append(queue, rel+"/")
			case model.DirectoryEntryTypeFile:
				stem, ok := strings.CutSuffix(e.Name, ".json")
				if !ok || !appName.MatchString(stem) || len(out.Records) >= recordCount {
					return nil, ErrIncompleteApp
				}
				body, err := read("data/" + rel)
				if err != nil {
					return nil, err
				}
				total += len(body)
				if total > dataLimit {
					return nil, ErrIncompleteApp
				}
				out.Records[rel] = body
			default:
				return nil, ErrIncompleteApp
			}
		}
	}
	return out, nil
}
