package packed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/dewebprotocol/malt-client/storage/durablefile"
	"github.com/dewebprotocol/malt-client/storage/kv"
	cid "github.com/ipfs/go-cid"
)

// Files uses canonical CID names in a private directory. The scope's exclusive
// database handle and namespace write lease cover the single staging file.
type Files struct{ dir string }

const temporary = ".pending"

func OpenFiles(dir string) (*Files, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("packed ArcSet path is not a directory: %s", dir)
	}
	f := &Files{dir: dir}
	if err := os.Remove(filepath.Join(dir, temporary)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return f, nil
}

func (f *Files) Get(ctx context.Context, root cid.Cid) ([]byte, error) {
	if err := kvstore.SpendReadWork(ctx, 1); err != nil {
		return nil, err
	}
	path := filepath.Join(f.dir, root.String())
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, kvstore.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > MaxBytes {
		return nil, fmt.Errorf("invalid packed ArcSet file %s", root)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, MaxBytes+1))
	if len(data) > MaxBytes {
		return nil, fmt.Errorf("oversize packed ArcSet %s", root)
	}
	return data, err
}

func (f *Files) Put(ctx context.Context, root cid.Cid, raw []byte) error {
	if !root.Defined() || len(raw) > MaxBytes {
		return fmt.Errorf("invalid packed ArcSet")
	}
	// An earlier interrupted publication may already have installed this file.
	old, err := f.Get(ctx, root)
	if err == nil {
		if !bytes.Equal(old, raw) {
			return fmt.Errorf("conflicting packed bytes for Root %s", root)
		}
		return durablefile.SyncDir(f.dir)
	}
	if !errors.Is(err, kvstore.ErrNotFound) {
		return err
	}
	pending := filepath.Join(f.dir, temporary)
	file, err := os.OpenFile(pending, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(pending)
	_, err = file.Write(raw)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close(), ctx.Err()); err != nil {
		return err
	}
	if err := durablefile.Rename(pending, filepath.Join(f.dir, root.String())); err != nil {
		return err
	}
	return durablefile.SyncDir(f.dir)
}

func (f *Files) Delete(ctx context.Context, root cid.Cid) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(f.dir, root.String()))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return f.ConfirmDurable(ctx)
}

func (f *Files) ConfirmDurable(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return durablefile.SyncDir(f.dir)
}

func (f *Files) Walk(ctx context.Context, visit func(cid.Cid, int64) error) error {
	dir, err := os.Open(f.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	for {
		entries, err := dir.ReadDir(128)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.Name() == temporary {
				continue
			}
			root, err := cid.Decode(entry.Name())
			if err != nil || root.String() != entry.Name() || !entry.Type().IsRegular() {
				return fmt.Errorf("unexpected packed ArcSet entry %q", entry.Name())
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if err := visit(root, info.Size()); err != nil {
				return err
			}
		}
	}
}
