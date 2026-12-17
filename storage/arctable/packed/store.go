// Package packed stores complete, immutable ArcSets by semantic Root. The
// caller serializes mutations with the corresponding durable owner index.
package packed

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/dewebprotocol/malt-client/storage/kv"
	cid "github.com/ipfs/go-cid"
)

const MaxBytes = 64 << 10

type Store interface {
	Get(context.Context, cid.Cid) ([]byte, error)
	Put(context.Context, cid.Cid, []byte) error
	Delete(context.Context, cid.Cid) error
	// ConfirmDurable also covers a deletion that is already visible to Walk.
	ConfirmDurable(context.Context) error
	Walk(context.Context, func(cid.Cid, int64) error) error
}

// KV uses an exclusively assigned keyspace, including for in-memory services.
type KV struct{ Store kvstore.KVStore }

func (k KV) Get(ctx context.Context, root cid.Cid) ([]byte, error) {
	return k.Store.Get(ctx, root.Bytes())
}

func (k KV) Put(ctx context.Context, root cid.Cid, raw []byte) error {
	old, err := k.Get(ctx, root)
	if err == nil {
		if !bytes.Equal(old, raw) {
			return fmt.Errorf("conflicting packed bytes for Root %s", root)
		}
		return kvstore.ConfirmDurable(ctx, k.Store)
	}
	if !errors.Is(err, kvstore.ErrNotFound) {
		return err
	}
	return k.Store.Put(ctx, root.Bytes(), raw)
}

func (k KV) Delete(ctx context.Context, root cid.Cid) error { return k.Store.Delete(ctx, root.Bytes()) }
func (k KV) ConfirmDurable(ctx context.Context) error       { return kvstore.ConfirmDurable(ctx, k.Store) }
func (k KV) Walk(ctx context.Context, visit func(cid.Cid, int64) error) error {
	it := k.Store.NewIterator(ctx, nil, nil)
	defer it.Close()
	for it.Next() {
		root, err := cid.Cast(it.Key())
		if err != nil {
			return err
		}
		if err := visit(root, int64(len(it.Value()))); err != nil {
			return err
		}
	}
	return it.Err()
}
