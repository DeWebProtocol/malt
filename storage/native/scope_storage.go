package embedded

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"

	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-client/storage/arctable/keyspace"
	"github.com/dewebprotocol/malt-client/storage/arctable/packed"
	"github.com/dewebprotocol/malt-client/storage/arctable/versioned"
	"github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/prefix"
	cid "github.com/ipfs/go-cid"
)

// ScopeStorage is exclusively assigned to one execution scope. Lineage owns
// immutable root records, auxiliary nodes and atomic batch receipts. Packed
// holds complete ArcSets selected by HEADs and explicit snapshot pins.
type ScopeStorage struct {
	Lineage kvstore.KVStore
	Packed  packed.Store
}

// WithScopeStorage borrows scope-specific stores. The caller owns their lifetime.
func WithScopeStorage(stores ScopeStorage) Option { return func(o *options) { o.arcsets = &stores } }
func (s ScopeStorage) table(scope string, views kvstore.KVStore) (*versioned.ArcTable, error) {
	return versioned.NewArcTable(versioned.WithKVStore(s.Lineage), versioned.WithMaterializedParents(), versioned.WithScopeStorage(typedNamespace(scope), views, s.Packed))
}

// An embedder injecting a single KV still gets disjoint logical stores and
// can reopen the service using only that KV.
func sharedScopeStorage(scope string, store kvstore.KVStore) ScopeStorage {
	suffix := base64.RawURLEncoding.EncodeToString([]byte(scope)) + "/"
	return ScopeStorage{Lineage: prefix.New(store, []byte("gateway/lineage/"+suffix)), Packed: packed.KV{Store: prefix.New(store, []byte("gateway/arcsets/"+suffix))}}
}

// Measure adds the logical keys and values physically held outside the primary
// KV. Batch receipts remain service metadata, as in the primary KV scan.
func (s ScopeStorage) Measure(ctx context.Context, scope string, stats *backend.StorageSnapshot) error {
	add := func(key, body uint64, aux bool) {
		stats.Keys++
		stats.KeyBytes += key
		stats.ValueBytes += body
		if aux {
			stats.UnclassifiedBytes += key + body
		} else {
			stats.ArcTableBytes += key + body
		}
	}
	it := s.Lineage.NewIterator(ctx, nil, nil)
	for it.Next() {
		k := it.Key()
		add(uint64(len(k)), uint64(len(it.Value())), bytes.HasPrefix(k, []byte(receiptPrefix)))
	}
	err := it.Err()
	it.Close()
	if err != nil {
		return err
	}
	return versioned.WalkPacked(ctx, typedNamespace(scope), s.Packed, func(root cid.Cid, n int64) error { add(uint64(len(root.Bytes())), uint64(n), false); return nil })
}

func checkLineageLayout(ctx context.Context, db kvstore.KVStore, namespace string) error {
	start := keyspace.VersionBlockPrefix(namespace)
	it := db.NewIterator(ctx, start, kvstore.PrefixEnd(start))
	defer it.Close()
	if it.Next() {
		return fmt.Errorf("scope contains the retired shared ArcTable layout; retain the original installation and replay into a fresh state directory")
	}
	return it.Err()
}
