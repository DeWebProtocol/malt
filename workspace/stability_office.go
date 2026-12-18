package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ErrOfficeBusy is a local hint to postpone checkout. A marker can survive a
// crash. MALT never removes it and does not treat it as a distributed lock.
var ErrOfficeBusy = errors.New("working file may be open in Office, close the document or inspect its owner file before retrying")

func officeDocument(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".doc", ".docx", ".docm", ".xls", ".xlsx", ".xlsm", ".xlsb", ".ppt", ".pptx", ".pptm":
		return true
	}
	return false
}

func ownerMarker(name string) bool {
	name = strings.ToLower(name)
	return strings.HasPrefix(name, "~$") && officeDocument(name) ||
		strings.HasPrefix(name, ".~lock.") && strings.HasSuffix(name, "#")
}

// Microsoft Office can replace the first one or two characters of the
// basename with "~$". Check the possible names in the same directory only.
func lockedBy(name string, owners map[string]bool) bool {
	if len(owners) == 0 {
		return false
	}
	name = strings.ToLower(name)
	if owners[".~lock."+name+"#"] || owners[name] {
		return true
	}
	if !officeDocument(name) {
		return false
	}
	ext := filepath.Ext(name)
	stem := []rune(strings.TrimSuffix(name, ext))
	for i := 0; i <= 2 && i < len(stem); i++ {
		if owners["~$"+string(stem[i:])+ext] {
			return true
		}
	}
	return false
}

// CheckOfficeCheckout checks replacements below an existing working directory.
// Prefer CheckOfficeCheckoutRoot when the caller already pinned the directory.
func CheckOfficeCheckout(dir string, changes []string) error {
	if len(changes) == 0 {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	return errors.Join(CheckOfficeCheckoutRoot(context.Background(), root, changes), root.Close())
}

// CheckOfficeCheckoutRoot checks only changed paths and subtrees actually
// being displaced. It reads names, never the identity inside an owner file.
func CheckOfficeCheckoutRoot(ctx context.Context, root *os.Root, changes []string) error {
	owners := make(map[string]map[string]bool)
	for _, change := range changes {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := filepath.FromSlash(change)
		if !filepath.IsLocal(name) || filepath.Clean(name) != name || name == "." {
			return fmt.Errorf("invalid checkout path %q", change)
		}
		parent := filepath.Dir(name)
		if _, ok := owners[parent]; !ok {
			entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(parent))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			markers := make(map[string]bool)
			for _, e := range entries {
				if ownerMarker(e.Name()) {
					markers[strings.ToLower(e.Name())] = true
				}
			}
			owners[parent] = markers
		}
		if lockedBy(filepath.Base(name), owners[parent]) {
			return fmt.Errorf("%w: %s", ErrOfficeBusy, name)
		}
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			continue
		}
		// A single directory deletion or type change can move a document
		// even if it has no separate entry in the checkout delta.
		err = fs.WalkDir(root.FS(), filepath.ToSlash(name), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if ownerMarker(entry.Name()) {
				return fmt.Errorf("%w: %s", ErrOfficeBusy, path)
			}
			return ctx.Err()
		})
		if err != nil {
			return err
		}
	}
	return nil
}
