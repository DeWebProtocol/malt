package badger

import (
	"context"
	"errors"
	"fmt"

	"github.com/dewebprotocol/malt-client/storage/kv"
	badgerdb "github.com/dgraph-io/badger/v4"
)

func setOperation(txn *badgerdb.Txn, op badgerBatchOp) error {
	if op.delete {
		return txn.Delete(op.key)
	}
	if op.external {
		return txn.SetEntry(badgerdb.NewEntry(op.key, op.value).WithMeta(largeValueMeta))
	}
	return txn.Set(op.key, op.value)
}

func (b *KV) commitBatch(ctx context.Context, ops []badgerBatchOp) error {
	defer b.tryCollectLargeValues()
	if b.opts.compact && !b.opts.inMemory {
		for _, op := range ops {
			if len(op.value) > scopedValueLogSize {
				return b.commitWithLargeValues(ctx, ops)
			}
		}
	}
	// Ordinary Badger transactions may run concurrently. The exclusive gate
	// is needed only for batches that span multiple physical transactions.
	b.mu.RLock()
	err := b.available(ctx)
	if err == nil {
		err = b.commitOperations(ctx, ops)
	}
	b.mu.RUnlock()
	if !errors.Is(err, badgerdb.ErrTxnTooBig) {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.available(ctx); err != nil {
		return err
	}
	return b.commitLargeBatch(ctx, ops)
}

func (b *KV) commitOperations(ctx context.Context, ops []badgerBatchOp) error {
	return b.db.Update(func(txn *badgerdb.Txn) error {
		for _, op := range ops {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !op.external && b.largeKeys[string(op.key)] {
				b.collectPending.Store(true)
			}
			if err := setOperation(txn, op); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}

// splitBatch validates every operation before any writes and lets Badger itself
// determine chunk boundaries, including both its byte and entry-count limits.
// A single entry that Badger cannot store still fails without side effects.
func (b *KV) splitBatch(ctx context.Context, ops []badgerBatchOp) ([][]badgerBatchOp, error) {
	txn := b.db.NewTransaction(true)
	defer func() { txn.Discard() }()
	var chunks [][]badgerBatchOp
	start := 0
	for i, op := range ops {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		err := setOperation(txn, op)
		if errors.Is(err, badgerdb.ErrTxnTooBig) && i > start {
			chunks = append(chunks, ops[start:i])
			start = i
			txn.Discard()
			txn = b.db.NewTransaction(true)
			err = setOperation(txn, op)
		}
		if err != nil {
			return nil, err
		}
	}
	if start < len(ops) {
		chunks = append(chunks, ops[start:])
	}
	return chunks, nil
}

func (b *KV) commitLargeBatch(ctx context.Context, ops []badgerBatchOp) error {
	chunks, err := b.splitBatch(ctx, ops)
	if err != nil {
		return err
	}
	before := b.db.NewTransaction(false)
	defer before.Discard()
	if !b.opts.inMemory {
		// A previous successful commit may have left harmless cleanup work.
		if err := b.removeJournalFiles(journalCommitted, journalTemporary); err != nil {
			return err
		}
		if err := b.writeJournal(ctx, before, ops); err != nil {
			// No data has changed yet. Cancellation or a preparation error is
			// harmless once any prepared intent has been durably retired.
			if cleanupErr := b.discardPreparedJournal(); cleanupErr != nil {
				return b.requireRecovery(errors.Join(err, cleanupErr))
			}
			return err
		}
	}
	rollback := func(cause error) error {
		var err error
		if b.opts.inMemory {
			err = b.restoreSnapshot(before, ops)
		} else {
			err = b.restoreJournal()
			if err == nil {
				err = b.retireJournal()
			}
			if err == nil {
				// Completion is already durable; a leftover sidecar is harmless.
				_ = b.removeJournalFiles(journalCommitted)
			}
		}
		if err != nil {
			return b.requireRecovery(errors.Join(cause, fmt.Errorf("rollback: %w", err)))
		}
		return cause
	}
	for i, chunk := range chunks {
		err := b.commitOperations(ctx, chunk)
		if err == nil && b.afterChunk != nil {
			err = b.afterChunk(i)
		}
		if err != nil {
			return rollback(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return rollback(err)
	}
	if !b.opts.inMemory {
		// The rename is the logical commit decision. Every data chunk and the
		// undo journal are already synced. Recovery rolls back only .pending.
		if err := b.retireJournal(); err != nil {
			// The commit decision may be durable. Do not return partial reads or
			// attempt an ambiguous rollback; reopening resolves the on-disk state.
			return b.requireRecovery(err)
		}
		if b.afterPublish != nil {
			b.afterPublish()
		}
		// Cleanup failure cannot undo an acknowledged commit. A subsequent
		// large batch or reopen retries cleanup of the committed journal.
		_ = b.removeJournalFiles(journalCommitted)
	}
	return nil
}

func (b *KV) requireRecovery(err error) error {
	b.failure = fmt.Errorf("Badger batch requires close and reopen for recovery: %w", err)
	return b.failure
}

func (b *KV) originalOperation(ctx context.Context, txn *badgerdb.Txn, key []byte) (badgerBatchOp, error) {
	if err := kvstore.SpendReadWork(ctx, 1); err != nil {
		return badgerBatchOp{}, err
	}
	op := badgerBatchOp{key: key}
	item, err := txn.Get(key)
	if errors.Is(err, badgerdb.ErrKeyNotFound) {
		op.delete = true
		return op, nil
	}
	if err != nil {
		return op, err
	}
	op.value, err = b.readValue(item)
	return op, err
}

// restoreOperations streams before-images through bounded transactions. It is
// deliberately independent of request cancellation: restoring atomicity must
// finish before any new reader or writer is admitted.
func (b *KV) restoreOperations(walk func(func(badgerBatchOp) error) error) error {
	txn := b.db.NewTransaction(true)
	defer func() { txn.Discard() }()
	err := walk(func(op badgerBatchOp) error {
		if err := b.prepareValue(context.Background(), &op); err != nil {
			return err
		}
		err := setOperation(txn, op)
		if errors.Is(err, badgerdb.ErrTxnTooBig) {
			if err := txn.Commit(); err != nil {
				return err
			}
			txn = b.db.NewTransaction(true)
			err = setOperation(txn, op)
		}
		return err
	})
	if err != nil {
		return err
	}
	return txn.Commit()
}

func (b *KV) restoreSnapshot(before *badgerdb.Txn, ops []badgerBatchOp) error {
	return b.restoreOperations(func(visit func(badgerBatchOp) error) error {
		for _, op := range ops {
			original, err := b.originalOperation(context.Background(), before, op.key)
			if err != nil {
				return err
			}
			if err := visit(original); err != nil {
				return err
			}
		}
		return nil
	})
}
