package fs

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
)

// RecordClass identifies an actual serialized primary-storage record. It does
// not classify authentication semantics or the logical values inside a record.
type RecordClass string

const (
	ObjectRecord     RecordClass = "value-object"
	GenerationRecord RecordClass = "generation"
	HeadRecord       RecordClass = "head"
	IndexRecord      RecordClass = "snapshot-index"
	OtherRecord      RecordClass = "other-primary"
)

// RecordWrite describes one primary record at the file-write boundary. Count
// WrittenBytes, including failed attempts, to measure application file writes.
// SerializedBytes describes the intended body and is not itself a write count.
// Reused objects have zero WrittenBytes. FileSynced and DirectorySynced report
// calls observed during this attempt; they are not device-level durability or
// filesystem/journal write amplification. A reused object's prior file sync is
// unknown, so FileSynced remains false even when its directory sync succeeds.
// Err is preserved when bytes were written or a rename preceded a failure.
type RecordWrite struct {
	Class           RecordClass
	Path            string
	SHA256          string
	SerializedBytes uint64
	WrittenBytes    uint64
	Reused          bool
	FileSynced      bool
	Published       bool
	DirectorySynced bool
	Err             error
}

// WriteObserver runs synchronously during serialized store operations, including
// open/recovery before the store is returned. It must not reenter the store. Keep it bounded and record
// any observer-output errors separately; it cannot change storage success.
// It must not panic. Events exclude the rebuildable auxiliary Badger index, root-lock files,
// directory creation and filesystem metadata. Account for those resources
// separately rather than treating them as zero-cost storage.
type WriteObserver func(RecordWrite)

// NewWithObserver opens the product snapshot-index store with an optional
// primary-record observer. New retains its existing behavior without one.
func NewWithObserver(root string, observer WriteObserver) (*KV, error) {
	return newWithModeAndObserver(root, syncDirectory, atomicSnapshotMode, observer)
}

// NewGenerationalWithObserver opens the incremental-generation generational store
// with the same record observer. It does not add an HTTP or product write route.
func NewGenerationalWithObserver(root string, observer WriteObserver) (*KV, error) {
	return newWithModeAndObserver(root, syncDirectory, incrementalGenerationMode, observer)
}

func (k *KV) describeWrite(root *os.Root, name string, data []byte) RecordWrite {
	class := OtherRecord
	path := name
	switch root {
	case k.objectsFS:
		class, path = ObjectRecord, filepath.Join(objectsDir, name)
	case k.generationsFS:
		class, path = GenerationRecord, filepath.Join(generationsDir, name)
	default:
		if name == headFile {
			class = HeadRecord
		} else if name == indexFile {
			class = IndexRecord
		}
	}
	digest := sha256.Sum256(data)
	return RecordWrite{Class: class, Path: filepath.ToSlash(path), SHA256: hex.EncodeToString(digest[:]), SerializedBytes: uint64(len(data))}
}

// StorageInventory is a separate filesystem-size observation, not an estimate
// of cumulative writes or allocator memory. AuxiliaryBytes includes the bounded,
// rebuildable disk index that is excluded from primary RecordWrite events.
type StorageInventory struct {
	PrimaryBytes   uint64
	PrimaryFiles   uint64
	AuxiliaryBytes uint64
	AuxiliaryFiles uint64
}

// InventoryStorage walks actual regular files while KV operations are paused.
// Auxiliary Badger compaction can still run; a concurrent disappearance is an
// error rather than a silently omitted file. This scan belongs outside request
// latency, and its bytes must not be used as a cumulative write counter.
func (k *KV) InventoryStorage() (StorageInventory, error) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	var result StorageInventory
	if k.closed {
		return result, errClosed
	}
	var err error
	result.PrimaryBytes, result.PrimaryFiles, err = inventoryFiles(k.rootFS.FS())
	if err != nil {
		return result, err
	}
	if k.generationalIndex != nil {
		root, err := os.OpenRoot(k.generationalIndex.directory)
		if err != nil {
			return result, err
		}
		defer root.Close()
		result.AuxiliaryBytes, result.AuxiliaryFiles, err = inventoryFiles(root.FS())
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

func inventoryFiles(root iofs.FS) (bytes, files uint64, err error) {
	err = iofs.WalkDir(root, ".", func(path string, entry iofs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() < 0 {
			return fmt.Errorf("storage inventory contains non-regular file %q", path)
		}
		bytes += uint64(info.Size())
		files++
		return nil
	})
	return
}
