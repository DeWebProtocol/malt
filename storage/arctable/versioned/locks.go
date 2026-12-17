package versioned

import (
	"context"
	"sync"
)

type materializationLockKey struct {
	namespace string
	root      string
}

type keyedLockEntry struct {
	semaphore  chan struct{}
	references int
}

// keyedLockSet provides exact, context-aware process coordination without
// retaining one mutex forever for every root ever observed.
type keyedLockSet struct {
	mu      sync.Mutex
	entries map[materializationLockKey]*keyedLockEntry
}

func newKeyedLockSet() *keyedLockSet {
	return &keyedLockSet{entries: make(map[materializationLockKey]*keyedLockEntry)}
}

func (s *keyedLockSet) acquire(ctx context.Context, key materializationLockKey) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	entry := s.entries[key]
	if entry == nil {
		entry = &keyedLockEntry{semaphore: make(chan struct{}, 1)}
		entry.semaphore <- struct{}{}
		s.entries[key] = entry
	}
	entry.references++
	s.mu.Unlock()

	select {
	case <-ctx.Done():
		s.dropReference(key, entry)
		return nil, ctx.Err()
	case <-entry.semaphore:
		if err := ctx.Err(); err != nil {
			entry.semaphore <- struct{}{}
			s.dropReference(key, entry)
			return nil, err
		}
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			entry.semaphore <- struct{}{}
			s.dropReference(key, entry)
		})
	}, nil
}

func (s *keyedLockSet) dropReference(key materializationLockKey, entry *keyedLockEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry.references--
	if entry.references == 0 && s.entries[key] == entry {
		delete(s.entries, key)
	}
}

func (s *keyedLockSet) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

var (
	materializationLocks = newKeyedLockSet()
	versionGraphLocks    = newKeyedLockSet()
)
