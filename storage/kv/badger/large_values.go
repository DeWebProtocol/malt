package badger

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dewebprotocol/malt-client/storage/durablefile"
	badgerdb "github.com/dgraph-io/badger/v4"
)

const (
	scopedValueLogSize = 8 << 20
	largeValueMeta     = 1
	largeValueDir      = ".malt-large-values"
	largeValueMarker   = ".malt-large-values-used"
)

// Only values above a compact log segment use an immutable file. The normal
// Badger row publishes its digest atomically.
func (b *KV) prepareValue(ctx context.Context, op *badgerBatchOp) error {
	if op.external || !b.opts.compact || b.opts.inMemory || len(op.value) <= scopedValueLogSize {
		return nil
	}
	if int64(len(op.value)) > badgerdb.DefaultOptions("").ValueLogFileSize {
		return fmt.Errorf("value exceeds Badger's single-value limit")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sum := sha256.Sum256(op.value)
	dir := filepath.Join(b.opts.path, largeValueDir)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("invalid large value directory %s", dir)
	}
	if len(b.largeKeys) == 0 {
		// This marker is outside the value directory. Losing the directory
		// must not turn a store containing references into an ordinary store.
		tmp, err := os.CreateTemp(dir, ".pending-")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		if err := errors.Join(tmp.Sync(), tmp.Close()); err != nil {
			return err
		}
		if err := durablefile.Rename(tmp.Name(), filepath.Join(b.opts.path, largeValueMarker)); err != nil {
			return err
		}
	}
	path := filepath.Join(dir, hex.EncodeToString(sum[:]))
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		tmp, err := os.CreateTemp(dir, ".pending-")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		if _, err = tmp.Write(op.value); err == nil {
			err = tmp.Sync()
		}
		if err = errors.Join(err, tmp.Close(), ctx.Err()); err != nil {
			return err
		}
		if err := durablefile.Rename(tmp.Name(), path); err != nil {
			return err
		}
	case err != nil:
		return err
	case !info.Mode().IsRegular() || info.Size() != int64(len(op.value)):
		return fmt.Errorf("invalid large value file %s", path)
	default:
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, file)
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
		if !bytes.Equal(h.Sum(nil), sum[:]) {
			return errors.New("large value checksum mismatch")
		}
	}
	if err := durablefile.SyncDir(dir); err != nil {
		return err
	}
	if err := durablefile.SyncDir(b.opts.path); err != nil {
		return err
	}
	op.value, op.external = sum[:], true
	if b.largeKeys == nil {
		b.largeKeys = make(map[string]bool)
	}
	if b.largeKeys[string(op.key)] {
		b.collectPending.Store(true)
	}
	b.largeKeys[string(op.key)] = true
	return nil
}

func (b *KV) readValue(item *badgerdb.Item) ([]byte, error) {
	value, err := item.ValueCopy(nil)
	if err != nil || item.UserMeta() != largeValueMeta {
		return value, err
	}
	if len(value) != sha256.Size {
		return nil, errors.New("invalid large value digest")
	}
	path := filepath.Join(b.opts.path, largeValueDir, hex.EncodeToString(value))
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= scopedValueLogSize || info.Size() > badgerdb.DefaultOptions("").ValueLogFileSize {
		return nil, fmt.Errorf("invalid large value file %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if !bytes.Equal(sum[:], value) {
		return nil, errors.New("large value checksum mismatch")
	}
	return data, nil
}

func (b *KV) commitWithLargeValues(ctx context.Context, ops []badgerBatchOp) (err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.available(ctx); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			b.collectPending.Store(true)
		}
	}()
	for i := range ops {
		if err := b.prepareValue(ctx, &ops[i]); err != nil {
			return err
		}
	}
	err = b.commitOperations(ctx, ops)
	if errors.Is(err, badgerdb.ErrTxnTooBig) {
		return b.commitLargeBatch(ctx, ops)
	}
	return err
}

func (b *KV) tryCollectLargeValues() {
	if !b.collectPending.Load() || b.readers.Load() != 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.failure != nil || b.readers.Load() != 0 || !b.collectPending.Swap(false) {
		return
	}
	if err := b.collectLargeValues(); err != nil {
		b.collectPending.Store(true)
	}
}

// Run after journal recovery or under the writer lock with no active
// iterators. A retired digest may still belong to an earlier MVCC snapshot.
func (b *KV) collectLargeValues() error {
	dir := filepath.Join(b.opts.path, largeValueDir)
	info, err := os.Lstat(dir)
	missingDir := errors.Is(err, os.ErrNotExist)
	if missingDir {
		_, err = os.Lstat(filepath.Join(b.opts.path, largeValueMarker))
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var files []os.DirEntry
	if !missingDir {
		if !info.IsDir() {
			return fmt.Errorf("invalid large value directory %s", dir)
		}
		if files, err = os.ReadDir(dir); err != nil {
			return err
		}
	}
	live := make(map[string]bool)
	keys := make(map[string]bool)
	err = b.db.View(func(txn *badgerdb.Txn) error {
		opts := badgerdb.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if it.Item().UserMeta() != largeValueMeta {
				continue
			}
			digest, err := it.Item().ValueCopy(nil)
			if err != nil {
				return err
			}
			if len(digest) != sha256.Size {
				return errors.New("invalid large value digest")
			}
			live[hex.EncodeToString(digest)] = true
			keys[string(it.Item().Key())] = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	b.largeKeys = keys
	for _, file := range files {
		name := file.Name()
		if live[name] {
			if !file.Type().IsRegular() {
				return fmt.Errorf("invalid large value file %s", name)
			}
			delete(live, name)
			continue
		}
		raw, err := hex.DecodeString(name)
		if !file.Type().IsRegular() || (!strings.HasPrefix(name, ".pending-") && (err != nil || len(raw) != sha256.Size)) {
			return fmt.Errorf("unexpected large value file %q", name)
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	for missing := range live {
		return fmt.Errorf("missing large value file %s: %w", missing, os.ErrNotExist)
	}
	if len(keys) == 0 {
		if !missingDir {
			if err := os.Remove(dir); err != nil {
				return err
			}
		}
		if err := os.Remove(filepath.Join(b.opts.path, largeValueMarker)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return durablefile.SyncDir(b.opts.path)
	}
	return durablefile.SyncDir(dir)
}
