// Package versioned provides a versioned ArcTable implementation using a KVStore.

package versioned

import (
	"github.com/dewebprotocol/malt-client/storage/arctable/bloom"
	"github.com/dewebprotocol/malt-client/storage/arctable/packed"
	"github.com/dewebprotocol/malt-client/storage/kv"
)

// Option configures an ArcTable instance.
type Option func(*options)

type options struct {
	scope               *scopeStorage
	kv                  kvstore.KVStore
	bloomCache          *bloom.BloomCache
	materializedParents bool
}

type scopeStorage struct {
	namespace string
	views     kvstore.KVStore
	packed    packed.Store
}

// WithScopeStorage selects bare semantic Root keys in the supplied authoritative
// KV. Auxiliary nodes and receipts can share its transaction. HEAD metadata and
// large mutable slots live in views, and small immutable views live in files.
func WithScopeStorage(namespace string, views kvstore.KVStore, files packed.Store) Option {
	return func(o *options) { o.scope = &scopeStorage{namespace, views, files} }
}

// WithMaterializedParents requires every parent to be an already committed
// version. Use a dedicated namespace whose writers all enforce this invariant.
// Immutable versions can then only point backwards to committed versions, so
// installing a new version needs no linear scan of its entire ancestry.
func WithMaterializedParents() Option {
	return func(o *options) { o.materializedParents = true }
}

// defaultOptions returns default ArcTable options.
func defaultOptions() *options {
	return &options{}
}

// WithKVStore sets the KVStore backend for the ArcTable.
func WithKVStore(kv kvstore.KVStore) Option {
	return func(o *options) {
		o.kv = kv
	}
}

// WithBloomCache enables the BloomCache for fast negative lookups.
func WithBloomCache(bloomCache *bloom.BloomCache) Option {
	return func(o *options) {
		o.bloomCache = bloomCache
	}
}
