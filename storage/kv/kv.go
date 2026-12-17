// Package kvstore defines a key-value store interface for MALT.
// This allows dependency injection - the concrete implementation
// (BadgerDB, in-memory, filesystem, etc.) can be chosen at runtime.
package kvstore

import (
	"context"
	"errors"
)

// ReadWorkBudget bounds physical read attempts made by a KVStore. Callers
// attach one budget to a context with WithReadWorkBudget; concrete stores spend
// it before point lookups and before examining iterator/index entries.
type ReadWorkBudget interface {
	Spend(uint64) error
}

type readWorkBudgetContextKey struct{}

// WithReadWorkBudget returns a context whose physical KV reads consume budget.
// A nil budget leaves ctx unchanged.
func WithReadWorkBudget(ctx context.Context, budget ReadWorkBudget) context.Context {
	if budget == nil {
		return ctx
	}
	return context.WithValue(ctx, readWorkBudgetContextKey{}, budget)
}

// SpendReadWork charges physical KV read work attached to ctx. It also checks
// cancellation before a store begins the corresponding read.
func SpendReadWork(ctx context.Context, work uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	budget, _ := ctx.Value(readWorkBudgetContextKey{}).(ReadWorkBudget)
	if budget == nil || work == 0 {
		return nil
	}
	return budget.Spend(work)
}

// ConfirmDurable resolves an uncertain but visible filesystem publication
// before another store relies on it or reclaims data from a prior generation.
func ConfirmDurable(ctx context.Context, store KVStore) error {
	if s, ok := store.(interface{ ConfirmDurable(context.Context) error }); ok {
		return s.ConfirmDurable(ctx)
	}
	return ctx.Err()
}

// ErrNotFound is returned when a key is not found.
var ErrNotFound = errors.New("key not found")

// ErrIteratorOutOfRange is returned when an iterator yields a key outside the
// byte range requested by its caller. It indicates a broken KVStore iterator
// contract rather than the end of a valid range.
var ErrIteratorOutOfRange = errors.New("iterator returned key outside requested range")

// PrefixEnd returns the exclusive upper bound for all keys beginning with
// prefix. A nil result means no finite upper bound exists (for example, for an
// empty prefix or one containing only 0xff bytes).
func PrefixEnd(prefix []byte) []byte {
	end := append([]byte(nil), prefix...)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] == 0xff {
			continue
		}
		end[i]++
		return end[:i+1]
	}
	return nil
}

// KVStore is a generic key-value store interface.
// All operations are thread-safe.
type KVStore interface {
	// Get retrieves a value by key.
	// Returns ErrNotFound if the key doesn't exist.
	Get(ctx context.Context, key []byte) ([]byte, error)

	// BatchGet retrieves multiple values by keys in a single operation.
	// Returns a map of key (as string) -> value for keys that were found.
	// Keys not found are omitted from the result map (no error returned).
	// Implementations should optimize for batch access (e.g., sorted traversal,
	// parallel lookup, or native multi-get APIs).
	BatchGet(ctx context.Context, keys [][]byte) (map[string][]byte, error)

	// Put stores a key-value pair.
	Put(ctx context.Context, key, value []byte) error

	// Delete removes a key.
	Delete(ctx context.Context, key []byte) error

	// Has checks if a key exists.
	Has(ctx context.Context, key []byte) (bool, error)

	// NewIterator creates an iterator over keys in byte-lexicographic order.
	// The range is [start, end): start is inclusive and end is exclusive. A nil
	// bound is unbounded in that direction.
	NewIterator(ctx context.Context, start, end []byte) Iterator

	// Batch returns a batch writer for atomic operations.
	Batch() Batch

	// Close releases resources.
	Close() error
}

// Iterator iterates over key-value pairs.
type Iterator interface {
	// Next advances to the next entry.
	Next() bool

	// Key returns the current key.
	Key() []byte

	// Value returns the current value.
	Value() []byte

	// Err returns any error encountered.
	Err() error

	// Close releases iterator resources.
	Close()
}

// Batch supports atomic batch writes.
type Batch interface {
	// Put adds a put operation to the batch.
	Put(key, value []byte) error

	// Delete adds a delete operation to the batch.
	Delete(key []byte) error

	// Commit executes all operations atomically.
	Commit(ctx context.Context) error

	// Cancel discards the batch.
	Cancel()
}
