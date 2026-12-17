package fs

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	badgerdb "github.com/dgraph-io/badger/v4"
)

const (
	generationalIndexDirectoryPrefix       = "malt-generational-fskv-index-"
	generationalKeyPrefix            byte  = 0x01
	generationalReferencePrefix      byte  = 0x02
	generationalIndexBatchOperations       = 4096
	generationalIndexMemTableBytes   int64 = 16 << 20
	generationalIndexBlockCacheBytes int64 = 32 << 20
	generationalIndexIndexCacheBytes int64 = 16 << 20
)

// generationalDiskIndex is a rebuildable, process-temporary lookup accelerator
// for the primary incremental-generation FSKV files. It deliberately lives
// outside the measured FSKV root: generations/, HEAD.json, and objects/ remain
// the only durable primary representation counted by RQ3. Keeping the lookup
// index on disk prevents every historical versioned ArcSet key from residing
// in the Gateway heap during a full repository replay.
type generationalDiskIndex struct {
	directory        string
	db               *badgerdb.DB
	beforeApplyChunk func(int, []generationOperation) error
}

func openGenerationalDiskIndex() (*generationalDiskIndex, error) {
	directory, err := os.MkdirTemp("", generationalIndexDirectoryPrefix)
	if err != nil {
		return nil, err
	}
	options := badgerdb.DefaultOptions(directory).
		WithLogger(nil).
		WithSyncWrites(false).
		WithDetectConflicts(false).
		WithMemTableSize(generationalIndexMemTableBytes).
		WithNumMemtables(2).
		WithNumLevelZeroTables(2).
		WithNumLevelZeroTablesStall(4).
		WithBlockCacheSize(generationalIndexBlockCacheBytes).
		WithIndexCacheSize(generationalIndexIndexCacheBytes)
	db, err := badgerdb.Open(options)
	if err != nil {
		return nil, errors.Join(err, removeGenerationalIndexDirectory(directory))
	}
	return &generationalDiskIndex{directory: directory, db: db}, nil
}

func generationalKey(key []byte) []byte {
	encoded := make([]byte, len(key)+1)
	encoded[0] = generationalKeyPrefix
	copy(encoded[1:], key)
	return encoded
}

func generationalReferenceKey(object string) ([]byte, error) {
	if !safeObjectPath(object) {
		return nil, fmt.Errorf("generational index contains non-canonical object %q", object)
	}
	name := filepath.Base(object)
	key := make([]byte, len(name)+1)
	key[0] = generationalReferencePrefix
	copy(key[1:], name)
	return key, nil
}

func (i *generationalDiskIndex) lookup(key []byte) (string, bool, error) {
	if i == nil || i.db == nil {
		return "", false, errors.New("generational disk index is closed")
	}
	var object string
	err := i.db.View(func(txn *badgerdb.Txn) error {
		item, err := txn.Get(generationalKey(key))
		if errors.Is(err, badgerdb.ErrKeyNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return item.Value(func(value []byte) error {
			object = string(value)
			return nil
		})
	})
	return object, object != "", err
}

func (i *generationalDiskIndex) lookupBatch(keys [][]byte) (map[string]string, error) {
	if i == nil || i.db == nil {
		return nil, errors.New("generational disk index is closed")
	}
	objects := make(map[string]string, len(keys))
	err := i.db.View(func(txn *badgerdb.Txn) error {
		for _, key := range keys {
			item, err := txn.Get(generationalKey(key))
			if errors.Is(err, badgerdb.ErrKeyNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			var object string
			if err := item.Value(func(value []byte) error {
				object = string(value)
				return nil
			}); err != nil {
				return err
			}
			if object == "" {
				return errors.New("generational disk index contains an empty object path")
			}
			objects[string(key)] = object
		}
		return nil
	})
	return objects, err
}

func (i *generationalDiskIndex) apply(operations []generationOperation) error {
	if i == nil || i.db == nil {
		return errors.New("generational disk index is closed")
	}
	// The index is derivative rather than authoritative, so a partially applied
	// failure is recovered by reopening and replaying the primary generation
	// chain. Chunking keeps a large initial repository snapshot below Badger's
	// transaction-size limit without retaining the full key set in memory.
	for offset := 0; offset < len(operations); offset += generationalIndexBatchOperations {
		limit := min(offset+generationalIndexBatchOperations, len(operations))
		chunk := offset / generationalIndexBatchOperations
		if i.beforeApplyChunk != nil {
			if err := i.beforeApplyChunk(chunk, operations[offset:limit]); err != nil {
				return err
			}
		}
		if err := i.db.Update(func(txn *badgerdb.Txn) error {
			for _, operation := range operations[offset:limit] {
				key, err := hex.DecodeString(operation.Key)
				if err != nil {
					return err
				}
				indexKey := generationalKey(key)
				old, oldExists, err := generationalObjectInTransaction(txn, indexKey)
				if err != nil {
					return err
				}
				if operation.Delete {
					if !oldExists {
						continue
					}
					if err := updateGenerationalReference(txn, old, -1); err != nil {
						return err
					}
					if err := txn.Delete(indexKey); err != nil {
						return err
					}
					continue
				}
				if oldExists && old == operation.Object {
					continue
				}
				if oldExists {
					if err := updateGenerationalReference(txn, old, -1); err != nil {
						return err
					}
				}
				if err := updateGenerationalReference(txn, operation.Object, 1); err != nil {
					return err
				}
				if err := txn.Set(indexKey, []byte(operation.Object)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func generationalObjectInTransaction(txn *badgerdb.Txn, key []byte) (string, bool, error) {
	item, err := txn.Get(key)
	if errors.Is(err, badgerdb.ErrKeyNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var object string
	if err := item.Value(func(value []byte) error {
		object = string(value)
		return nil
	}); err != nil {
		return "", false, err
	}
	return object, true, nil
}

func updateGenerationalReference(txn *badgerdb.Txn, object string, delta int64) error {
	key, err := generationalReferenceKey(object)
	if err != nil {
		return err
	}
	var count uint64
	item, err := txn.Get(key)
	if err == nil {
		if err := item.Value(func(value []byte) error {
			if len(value) != 8 {
				return errors.New("generational object reference count has invalid width")
			}
			count = binary.BigEndian.Uint64(value)
			return nil
		}); err != nil {
			return err
		}
	} else if !errors.Is(err, badgerdb.ErrKeyNotFound) {
		return err
	}
	if delta < 0 {
		if count == 0 {
			return fmt.Errorf("generational object %q reference count underflow", object)
		}
		count--
	} else {
		if count == ^uint64(0) {
			return fmt.Errorf("generational object %q reference count overflow", object)
		}
		count++
	}
	if count == 0 {
		return txn.Delete(key)
	}
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], count)
	return txn.Set(key, encoded[:])
}

func (i *generationalDiskIndex) iterate(start, end []byte, visit func([]byte, string) error) error {
	if i == nil || i.db == nil {
		return errors.New("generational disk index is closed")
	}
	return i.db.View(func(txn *badgerdb.Txn) error {
		options := badgerdb.DefaultIteratorOptions
		options.PrefetchValues = true
		iterator := txn.NewIterator(options)
		defer iterator.Close()
		seek := []byte{generationalKeyPrefix}
		if start != nil {
			seek = generationalKey(start)
		}
		for iterator.Seek(seek); iterator.Valid(); iterator.Next() {
			item := iterator.Item()
			encoded := item.Key()
			if len(encoded) == 0 || encoded[0] != generationalKeyPrefix {
				break
			}
			key := append([]byte(nil), encoded[1:]...)
			if end != nil && compareKeys(key, end) >= 0 {
				break
			}
			var object string
			if err := item.Value(func(value []byte) error {
				object = string(value)
				return nil
			}); err != nil {
				return err
			}
			if err := visit(key, object); err != nil {
				return err
			}
		}
		return nil
	})
}

func (i *generationalDiskIndex) iterateReferences(visit func(string) error) error {
	if i == nil || i.db == nil {
		return errors.New("generational disk index is closed")
	}
	return i.db.View(func(txn *badgerdb.Txn) error {
		options := badgerdb.DefaultIteratorOptions
		options.PrefetchValues = false
		iterator := txn.NewIterator(options)
		defer iterator.Close()
		prefix := []byte{generationalReferencePrefix}
		for iterator.Seek(prefix); iterator.ValidForPrefix(prefix); iterator.Next() {
			key := iterator.Item().Key()
			if err := visit(string(key[1:])); err != nil {
				return err
			}
		}
		return nil
	})
}

func (i *generationalDiskIndex) references(name string) (bool, error) {
	if i == nil || i.db == nil || !canonicalObjectName(name) {
		return false, errors.New("invalid generational object reference lookup")
	}
	key := append([]byte{generationalReferencePrefix}, name...)
	err := i.db.View(func(txn *badgerdb.Txn) error {
		_, err := txn.Get(key)
		return err
	})
	if errors.Is(err, badgerdb.ErrKeyNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (i *generationalDiskIndex) close() error {
	if i == nil {
		return nil
	}
	db := i.db
	directory := i.directory
	i.db = nil
	i.directory = ""
	var closeErr error
	if db != nil {
		closeErr = db.Close()
	}
	return errors.Join(closeErr, removeGenerationalIndexDirectory(directory))
}

func removeGenerationalIndexDirectory(directory string) error {
	if directory == "" {
		return nil
	}
	clean := filepath.Clean(directory)
	if !filepath.IsAbs(clean) || filepath.Dir(clean) != filepath.Clean(os.TempDir()) || !strings.HasPrefix(filepath.Base(clean), generationalIndexDirectoryPrefix) {
		return fmt.Errorf("refuse to remove unrecognized generational index directory %q", directory)
	}
	info, err := os.Lstat(clean)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("generational index path %q is not a real directory", clean)
	}
	return os.RemoveAll(clean)
}
