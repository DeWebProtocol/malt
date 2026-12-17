// Package badger provides a BadgerDB-based KVStore implementation.
package badger

// Option configures a BadgerDB KVStore.
type Option func(*options)

type options struct {
	path     string
	inMemory bool
	compact  bool
}

func defaultOptions() *options {
	return &options{
		path:     "./data/malt.db",
		inMemory: false,
	}
}

// WithPath sets the database path.
func WithPath(path string) Option {
	return func(o *options) {
		o.path = path
	}
}

// WithSmallFootprint sizes buffers for many independently open disk databases.
func WithSmallFootprint() Option { return func(o *options) { o.compact = true } }

// WithInMemory sets whether to run in memory mode.
func WithInMemory(inMemory bool) Option {
	return func(o *options) {
		o.inMemory = inMemory
	}
}
