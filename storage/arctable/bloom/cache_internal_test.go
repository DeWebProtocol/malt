package bloom

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/storage/kv/memory"
)

func TestBloomCacheQueriesPinFilterAcrossEvictionAndAdd(t *testing.T) {
	for _, test := range []struct {
		name  string
		query func(context.Context, *BloomCache, string, string) (bool, error)
	}{
		{
			name: "single",
			query: func(ctx context.Context, cache *BloomCache, namespace, path string) (bool, error) {
				return cache.MightContain(ctx, namespace, path)
			},
		},
		{
			name: "batch",
			query: func(ctx context.Context, cache *BloomCache, namespace, path string) (bool, error) {
				result, err := cache.MightContainBatch(ctx, namespace, []string{path})
				return result[path], err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			cache := NewBloomCache(memory.New(), 1)
			if err := cache.CreateNamespace(ctx, "target", &NamespaceConfig{
				ExpectedItems:     10_000,
				FalsePositiveRate: 0.0001,
			}); err != nil {
				t.Fatal(err)
			}

			oldFilter := cache.cacheGet("target")
			if oldFilter == nil {
				t.Fatal("target filter was not cached")
			}
			oldFilter.mu.Lock()
			filterLocked := true
			defer func() {
				if filterLocked {
					oldFilter.mu.Unlock()
				}
			}()

			// Hold the LRU lock so the query is known to own operationMu while
			// loading the cached filter. Once released, Test remains blocked on
			// oldFilter.mu; operationMu must stay held for that entire interval.
			cache.mu.Lock()
			cacheLocked := true
			defer func() {
				if cacheLocked {
					cache.mu.Unlock()
				}
			}()

			type queryResult struct {
				present bool
				err     error
			}
			queryDone := make(chan queryResult, 1)
			go func() {
				present, err := test.query(ctx, cache, "target", "new/path")
				queryDone <- queryResult{present: present, err: err}
			}()

			deadline := time.Now().Add(5 * time.Second)
			for cache.operationMu.TryLock() {
				cache.operationMu.Unlock()
				if time.Now().After(deadline) {
					t.Fatal("query did not enter the Bloom cache operation")
				}
				runtime.Gosched()
			}
			cache.mu.Unlock()
			cacheLocked = false

			updateDone := make(chan error, 1)
			go func() {
				if err := cache.CreateNamespace(ctx, "evictor", nil); err != nil {
					updateDone <- fmt.Errorf("create evictor namespace: %w", err)
					return
				}
				updateDone <- cache.Add(ctx, "target", []string{"new/path"})
			}()

			select {
			case err := <-updateDone:
				t.Fatalf("eviction and add overtook an in-flight query: %v", err)
			case <-time.After(100 * time.Millisecond):
			}

			oldFilter.mu.Unlock()
			filterLocked = false
			result := <-queryDone
			if result.err != nil {
				t.Fatalf("query failed: %v", result.err)
			}
			if result.present {
				t.Fatal("empty pre-update filter unexpectedly contained new/path")
			}
			if err := <-updateDone; err != nil {
				t.Fatal(err)
			}
			present, err := cache.MightContain(ctx, "target", "new/path")
			if err != nil {
				t.Fatal(err)
			}
			if !present {
				t.Fatal("reloaded filter lost new/path after eviction and add")
			}
		})
	}
}
