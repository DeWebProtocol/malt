package versioned

import (
	"context"
	"sync"

	"golang.org/x/sync/semaphore"
)

const viewReaders int64 = 1 << 32

type viewLockEntry struct {
	semaphore  *semaphore.Weighted
	references int
	// Each handle sweeps its own packed store after a failed publication.
	// Only holders of the namespace write lease access this generation.
	sweepGeneration uint64
}

type viewLockSet struct {
	mu      sync.Mutex
	entries map[string]*viewLockEntry
}

var completeViewLocks = &viewLockSet{entries: make(map[string]*viewLockEntry)}

// Views are mutable accelerators shared by ArcTable instances over the same
// namespace. Readers run concurrently; replacement waits for active readers.
// Scoped handles retain the generation between leases. The last handle or
// lease releases the entry, including after a canceled acquisition.
func (s *viewLockSet) retain(namespace string) (*viewLockEntry, func()) {
	s.mu.Lock()
	entry := s.entries[namespace]
	if entry == nil {
		entry = &viewLockEntry{semaphore: semaphore.NewWeighted(viewReaders)}
		s.entries[namespace] = entry
	}
	entry.references++
	s.mu.Unlock()
	return entry, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		entry.references--
		if entry.references == 0 {
			delete(s.entries, namespace)
		}
	}
}

func (s *viewLockSet) acquire(ctx context.Context, namespace string, write bool) (func(), error) {
	entry, drop := s.retain(namespace)
	weight := int64(1)
	if write {
		weight = viewReaders
	}
	if err := entry.semaphore.Acquire(ctx, weight); err != nil {
		drop()
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(func() { entry.semaphore.Release(weight); drop() }) }, nil
}
