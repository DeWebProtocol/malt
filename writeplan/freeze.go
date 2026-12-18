package writeplan

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/dewebprotocol/malt-client/internal/durablefile"
	"github.com/dewebprotocol/malt-client/internal/securefile"
	"github.com/dewebprotocol/malt-core/protocol"
	cid "github.com/ipfs/go-cid"
)

// frozenPlan is local bookkeeping. Neither the filesystem layout nor these
// names are part of a published UnixFS tree.
type frozenPlan struct {
	Base, Root    cid.Cid
	TransactionID string
	Candidates    []protocol.AuthenticationCandidate
	Blocks        []cid.Cid
	Required      []cid.Cid
}

// Freeze durably copies a complete publication to an unused directory, so the
// source staging area and working files are no longer needed for an exact retry.
// The caller holds its plan lease and owns recovery of the parent directory.
func Freeze(ctx context.Context, directory string, p Plan) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.validate(); err != nil {
		return err
	}
	if _, err := os.Lstat(directory); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(directory)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	if err := durablefile.SyncParent(parent); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(parent, ".malt-freeze-")
	if err != nil {
		return err
	}
	defer func() {
		if staging != "" {
			_ = os.RemoveAll(staging)
		}
	}()
	m := frozenPlan{Base: p.Base, Root: p.Root, TransactionID: p.TransactionID, Candidates: p.Candidates, Required: p.Required}
	seen := make(map[string]bool, len(p.Blocks))
	for _, b := range p.Blocks {
		data, err := readBlock(ctx, b)
		if err != nil {
			return err
		}
		name := b.CID.String()
		if !seen[name] {
			if err = writeFrozenFile(filepath.Join(staging, name), data); err != nil {
				return err
			}
			seen[name] = true
		}
		m.Blocks = append(m.Blocks, b.CID)
	}
	manifest, err := json.Marshal(m)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(manifest)
	if err = writeFrozenFile(filepath.Join(staging, "plan.json"), manifest); err != nil {
		return err
	}
	if err = writeFrozenFile(filepath.Join(staging, "plan.sha256"), digest[:]); err != nil {
		return err
	}
	if err = durablefile.SyncParent(filepath.Join(staging, "plan.json")); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.Rename(staging, directory); err != nil {
		return err
	}
	staging = ""
	return durablefile.SyncParent(directory)
}

func writeFrozenFile(path string, body []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = securefile.Secure(path); err == nil {
		if _, err = f.Write(body); err == nil {
			err = f.Sync()
		}
	}
	return errors.Join(err, f.Close())
}

func readFrozenFile(directory, name string) ([]byte, error) {
	info, err := os.Lstat(filepath.Join(directory, name))
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("invalid frozen plan file %q", name)
	}
	f, err := os.OpenInRoot(directory, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, fmt.Errorf("frozen plan file %q changed during open", name)
	}
	return io.ReadAll(f)
}

// Thaw reads the local candidate metadata. Persist preflights all block CIDs
// before the first network write and checks them again during upload.
func Thaw(directory string) (Plan, error) {
	info, err := os.Lstat(directory)
	if err != nil {
		return Plan{}, err
	}
	if !info.IsDir() {
		return Plan{}, fmt.Errorf("frozen plan requires a real directory")
	}
	body, err := readFrozenFile(directory, "plan.json")
	if err != nil {
		return Plan{}, err
	}
	checksum, err := readFrozenFile(directory, "plan.sha256")
	if err != nil {
		return Plan{}, err
	}
	if len(checksum) != sha256.Size || [sha256.Size]byte(checksum) != sha256.Sum256(body) {
		return Plan{}, fmt.Errorf("frozen publication metadata checksum mismatch")
	}
	var m frozenPlan
	if err = json.Unmarshal(body, &m); err != nil {
		return Plan{}, err
	}
	p := Plan{Root: m.Root, Base: m.Base, TransactionID: m.TransactionID, Candidates: m.Candidates, Required: m.Required}
	for _, key := range m.Blocks {
		p.Blocks = append(p.Blocks, Block{CID: key, Read: func(ctx context.Context) ([]byte, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return readFrozenFile(directory, key.String())
		}})
	}
	if err = p.validate(); err != nil {
		return Plan{}, err
	}
	return p, nil
}
