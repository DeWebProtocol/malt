package unixfs

import (
	"strings"

	model "github.com/dewebprotocol/malt-client/unixfs/model"
	cid "github.com/ipfs/go-cid"
)

// DirectoryChild describes an already materialized child. Manifest is the
// immutable directory payload; Root is the authenticated object (or file).
// Descendants contains child-relative bindings without @payload.
type DirectoryChild struct {
	Name        string
	Directory   bool
	Root        cid.Cid
	Manifest    cid.Cid
	Descendants map[string]cid.Cid
}

// ProjectDirectoryBindings is the shared application projection used by both
// staged materialization and typed mutation planning. Callers validate names
// and targets. An unsupported layout returns nil.
func ProjectDirectoryBindings(layout LayoutKind, children []DirectoryChild) map[string]cid.Cid {
	if layout != LayoutFlatV1 && layout != LayoutRootedV1 {
		return nil
	}
	bindings := make(map[string]cid.Cid, len(children))
	for _, child := range children {
		if layout == LayoutRootedV1 {
			bindings[child.Name] = child.Root
			continue
		}
		label, _ := model.FlatPathLabel(child.Name)
		if !child.Directory {
			bindings[string(label)] = child.Root
			continue
		}
		bindings[string(label)] = child.Manifest
		for name, target := range child.Descendants {
			path := child.Name + "/" + strings.TrimPrefix(name, "/")
			encoded, _ := model.FlatPathLabel(path)
			bindings[string(encoded)] = target
		}
	}
	return bindings
}
