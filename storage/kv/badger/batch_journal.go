package badger

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/dewebprotocol/malt-client/storage/durablefile"
	badgerdb "github.com/dgraph-io/badger/v4"
)

const (
	journalTemporary = ".malt-batch-undo.tmp"
	journalPending   = ".malt-batch-undo.pending"
	journalCommitted = ".malt-batch-undo.committed"
	journalMagic     = "MALT-BADGER-UNDO\x01"
	journalAbsent    = ^uint64(0)
)

// The sidecar is private backend state, never part of the public KV keyspace.
// Layout: magic, uint64 operation count, (uint64 key size, uint64 value size,
// key, value)*, SHA-256 of all preceding bytes. journalAbsent encodes a missing
// original key, separately from an existing empty value. All integers are BE.
func (b *KV) journalPath(name string) string { return filepath.Join(b.opts.path, name) }

// Only temporary and completed journals may be removed. A pending journal must
// first be retired by a durable rename, including after rollback: Windows has
// no directory-fsync primitive that could make its deletion a durable decision.
func (b *KV) removeJournalFiles(names ...string) error {
	changed := false
	for _, name := range names {
		err := os.Remove(b.journalPath(name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		changed = true
	}
	if changed {
		return durablefile.SyncDir(b.opts.path)
	}
	return nil
}

func (b *KV) renameJournal(from, to string) error {
	if err := durablefile.Rename(b.journalPath(from), b.journalPath(to)); err != nil {
		return err
	}
	return durablefile.SyncDir(b.opts.path)
}

// Retiring a journal means its data is final, either committed or rolled back.
// A completed sidecar left by best-effort cleanup is always harmless.
func (b *KV) retireJournal() error {
	if err := b.renameJournal(journalPending, journalCommitted); err != nil {
		return err
	}
	if b.afterRetire != nil {
		b.afterRetire()
	}
	return nil
}

func (b *KV) discardPreparedJournal() error {
	if _, err := os.Stat(b.journalPath(journalPending)); err == nil {
		if err := b.retireJournal(); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return b.removeJournalFiles(journalCommitted, journalTemporary)
}

func (b *KV) writeJournal(ctx context.Context, before *badgerdb.Txn, ops []badgerBatchOp) error {
	f, err := os.OpenFile(b.journalPath(journalTemporary), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	digest := sha256.New()
	out := bufio.NewWriter(io.MultiWriter(f, digest))
	if _, err := io.WriteString(out, journalMagic); err != nil {
		return err
	}
	if err := binary.Write(out, binary.BigEndian, uint64(len(ops))); err != nil {
		return err
	}
	for _, op := range ops {
		original, err := b.originalOperation(ctx, before, op.key)
		if err != nil {
			return err
		}
		valueSize := uint64(len(original.value))
		if original.delete {
			valueSize = journalAbsent
		}
		if err := binary.Write(out, binary.BigEndian, [2]uint64{uint64(len(op.key)), valueSize}); err != nil {
			return err
		}
		if _, err := out.Write(op.key); err != nil {
			return err
		}
		if _, err := out.Write(original.value); err != nil {
			return err
		}
	}
	if err := out.Flush(); err != nil {
		return err
	}
	if _, err := f.Write(digest.Sum(nil)); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return b.renameJournal(journalTemporary, journalPending)
}

func verifyJournal(f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size() - sha256.Size
	if size < int64(len(journalMagic)+8) {
		return 0, errors.New("truncated batch undo journal")
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, io.NewSectionReader(f, 0, size)); err != nil {
		return 0, err
	}
	checksum := make([]byte, sha256.Size)
	if _, err := f.ReadAt(checksum, size); err != nil {
		return 0, err
	}
	if !bytes.Equal(checksum, digest.Sum(nil)) {
		return 0, errors.New("batch undo journal checksum mismatch")
	}
	return size, nil
}

func walkJournal(f *os.File, size int64, visit func(badgerBatchOp) error) error {
	r := io.NewSectionReader(f, 0, size)
	magic := make([]byte, len(journalMagic))
	if _, err := io.ReadFull(r, magic); err != nil {
		return err
	}
	if string(magic) != journalMagic {
		return errors.New("unknown batch undo journal format")
	}
	var count uint64
	if err := binary.Read(r, binary.BigEndian, &count); err != nil {
		return err
	}
	remaining := uint64(size) - uint64(len(journalMagic)+8)
	if count > remaining/16 {
		return errors.New("invalid batch undo operation count")
	}
	for range count {
		var sizes [2]uint64
		if err := binary.Read(r, binary.BigEndian, &sizes); err != nil {
			return err
		}
		if remaining < 16 {
			return errors.New("truncated batch undo entry")
		}
		remaining -= 16
		keySize, valueSize := sizes[0], sizes[1]
		absent := valueSize == journalAbsent
		if absent {
			valueSize = 0
		}
		if keySize == 0 || keySize > 65535 || keySize > remaining || valueSize > remaining-keySize {
			return errors.New("invalid batch undo entry sizes")
		}
		remaining -= keySize + valueSize
		op := badgerBatchOp{key: make([]byte, keySize), value: make([]byte, valueSize), delete: absent}
		if _, err := io.ReadFull(r, op.key); err != nil {
			return err
		}
		if _, err := io.ReadFull(r, op.value); err != nil {
			return err
		}
		if visit != nil {
			if err := visit(op); err != nil {
				return err
			}
		}
	}
	if remaining != 0 {
		return errors.New("trailing batch undo data")
	}
	return nil
}

func (b *KV) restoreJournal() error {
	f, err := os.Open(b.journalPath(journalPending))
	if err != nil {
		return err
	}
	defer f.Close()
	size, err := verifyJournal(f)
	if err != nil {
		return err
	}
	// Check the complete framing before restoring the first physical chunk.
	if err := walkJournal(f, size, nil); err != nil {
		return err
	}
	return b.restoreOperations(func(visit func(badgerBatchOp) error) error {
		return walkJournal(f, size, visit)
	})
}

func (b *KV) recoverBatch() error {
	if b.opts.inMemory {
		return nil
	}
	_, pendingErr := os.Stat(b.journalPath(journalPending))
	if pendingErr != nil && !errors.Is(pendingErr, os.ErrNotExist) {
		return pendingErr
	}
	if pendingErr == nil {
		// A stale completed journal can coexist with a newer pending batch:
		// cleanup deletion is not a durability boundary. Only pending needs undo.
		if err := b.restoreJournal(); err != nil {
			return err
		}
		if err := b.retireJournal(); err != nil {
			return err
		}
	}
	// .tmp was never prepared; .committed has already reached the durable
	// commit or rollback decision. Pending recovery is idempotent.
	return b.removeJournalFiles(journalCommitted, journalTemporary)
}
