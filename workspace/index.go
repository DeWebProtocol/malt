// Package workspace tracks local files independently of remote branch tips and
// root acceptance. Index entries describe one frozen tree, never a live view.
package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"github.com/dewebprotocol/malt-client/internal/durablefile"
	"github.com/dewebprotocol/malt-client/internal/securefile"
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

// Entry uses raw file CIDs for local comparison, including for encrypted
// Buckets. Neither plaintext CIDs nor filenames leave this local index.
type Entry struct {
	CID      string      `json:"cid,omitempty"`
	Chunks   []string    `json:"chunks,omitempty"`
	Size     int64       `json:"size,omitempty"`
	Mode     os.FileMode `json:"mode"`
	Modified int64       `json:"modified,omitempty"`
}

func File(info os.FileInfo, content io.Reader) (Entry, error) {
	return ChunkedFile(info, content, 0)
}

// ChunkedFile also records raw block identities for large plain files, in
// the same pass as the whole-file digest. Hints never establish file identity.
func ChunkedFile(info os.FileInfo, content io.Reader, chunkSize int) (Entry, error) {
	entry := Entry{Mode: info.Mode(), Modified: info.ModTime().UnixNano()}
	if content != nil {
		h := sha256.New()
		if chunkSize > 0 && info.Mode().IsRegular() && info.Size() > int64(chunkSize) {
			reader := io.TeeReader(content, h)
			chunk := sha256.New()
			buf := make([]byte, 32*1024)
			for {
				chunk.Reset()
				n, err := io.CopyBuffer(chunk, io.LimitReader(reader, int64(chunkSize)), buf)
				if err != nil {
					return Entry{}, err
				}
				if n > 0 {
					sum, err := mh.Encode(chunk.Sum(nil), mh.SHA2_256)
					if err != nil {
						return Entry{}, err
					}
					entry.Chunks = append(entry.Chunks, cid.NewCidV1(cid.Raw, sum).String())
					entry.Size += n
				}
				if n < int64(chunkSize) {
					break
				}
			}
		} else {
			n, err := io.Copy(h, content)
			if err != nil {
				return Entry{}, err
			}
			entry.Size = n
		}
		sum, err := mh.Encode(h.Sum(nil), mh.SHA2_256)
		if err != nil {
			return Entry{}, err
		}
		entry.CID = cid.NewCidV1(cid.Raw, sum).String()
	}
	return entry, nil
}

type Tree map[string]Entry
type Index map[string]Tree

type Change struct {
	Binding string `json:"binding"`
	Path    string `json:"path"`
	Status  string `json:"status"`
}

func (a Entry) same(b Entry, path string, plain bool) bool {
	// A checkout creates directories at different times on different devices.
	// UnixFS also has no authenticated host permission or mtime fields.
	if a.Mode.Type() != b.Mode.Type() || a.CID != b.CID || a.Size != b.Size {
		return false
	}
	// The binding root belongs to this device. Checkout preserves its
	// permissions even when the source machine's directory mode differs.
	if plain || (path == "" && a.Mode.IsDir()) {
		return true
	}
	return a.Mode == b.Mode && (a.Mode.IsDir() || a.Mode&os.ModeSymlink != 0 || a.Modified == b.Modified)
}

func (t Tree) Equal(next Tree, plain bool) bool {
	if len(t) != len(next) {
		return false
	}
	for p, v := range t {
		if n, ok := next[p]; !ok || !v.same(n, p, plain) {
			return false
		}
	}
	return true
}

func (i Index) Diff(next Index, plain bool) []Change {
	var changes []Change
	for id, t := range i {
		for path, old := range t {
			if n, ok := next[id][path]; !ok {
				changes = append(changes, Change{id, path, "deleted"})
			} else if !old.same(n, path, plain) {
				changes = append(changes, Change{id, path, "modified"})
			}
		}
	}
	for id, t := range next {
		for path := range t {
			if _, ok := i[id][path]; !ok {
				changes = append(changes, Change{id, path, "added"})
			}
		}
	}
	sort.Slice(changes, func(i, j int) bool {
		a, b := changes[i], changes[j]
		if a.Binding != b.Binding {
			return a.Binding < b.Binding
		}
		return a.Path < b.Path
	})
	return changes
}

// Save installs an immutable index before the calling transaction references
// it. Its content address keeps pending and installed trees distinct.
func (i Index) Save(dir string) (string, error) {
	data, err := json.Marshal(i)
	if err != nil {
		return "", err
	}
	id := fmt.Sprintf("%x", sha256.Sum256(data))
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	if err = durablefile.SyncParent(dir); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, ".index-*")
	if err != nil {
		return "", err
	}
	name := file.Name()
	defer os.Remove(name)
	if err = securefile.Secure(name); err == nil {
		_, err = file.Write(data)
	}
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, id)
	if err = os.Rename(name, dst); err != nil {
		return "", err
	}
	return id, durablefile.SyncParent(dst)
}

func Load(dir, id string) (Index, error) {
	if id == "" {
		return Index{}, nil
	}
	if b, err := hex.DecodeString(id); err != nil || len(b) != sha256.Size {
		return nil, fmt.Errorf("invalid workspace index reference")
	}
	data, err := os.ReadFile(filepath.Join(dir, id))
	if err != nil {
		return nil, err
	}
	if id != fmt.Sprintf("%x", sha256.Sum256(data)) {
		return nil, fmt.Errorf("workspace index does not match its reference")
	}
	var result Index
	if err = json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// RetainCurrent reclaims superseded snapshots under the caller's exclusive
// plan lock. Only call after loading the installed index and confirming
// there is no pending commit. An interrupted save can leave an orphan here.
func RetainCurrent(dir, id string) error {
	if b, err := hex.DecodeString(id); err != nil || len(b) != sha256.Size || hex.EncodeToString(b) != id {
		return fmt.Errorf("invalid workspace index reference")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("workspace index must be a directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	installed, err := root.Lstat(id)
	if err != nil {
		return err
	}
	if !installed.Mode().IsRegular() {
		return fmt.Errorf("workspace index is not a regular file")
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == id || !entry.Type().IsRegular() {
			continue
		}
		if b, err := hex.DecodeString(name); err != nil || len(b) != sha256.Size || hex.EncodeToString(b) != name {
			continue
		}
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
