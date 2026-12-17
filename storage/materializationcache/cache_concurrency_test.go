package materializationcache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/arcset/materializer"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
)

func TestCanceledLeaderDoesNotFailHealthyWaiterOrServeCanceledMemoryHit(t *testing.T) {
	backends := cacheTestBackends(t)
	ref, values := cacheTestNode(t, backends, map[int]cid.Cid{11: cacheTestRoot(t, 0x82)})
	cache, err := New(t.Context(), memory.New(), Config{MemoryBytes: 1 << 20, DiskPayloadBytes: 1 << 20, WriteQueue: 4}, backends)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	source := newGatedNodes(values, true)
	wrapped := cache.Wrap("scope-cancel", source)

	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	leaderResult := make(chan error, 1)
	go func() {
		_, err := wrapped.GetNode(leaderCtx, ref)
		leaderResult <- err
	}()
	waitForSignal(t, source.started, "leader source read")

	type batchResult struct {
		values []commitment.Cell
		err    error
	}
	waiterResult := make(chan batchResult, 1)
	go func() {
		values, err := wrapped.GetNode(t.Context(), ref)
		waiterResult <- batchResult{values: values, err: err}
	}()
	select {
	case result := <-waiterResult:
		t.Fatalf("healthy waiter completed before leader cancellation: %v", result.err)
	case <-time.After(25 * time.Millisecond):
	}
	cancelLeader()
	if err := waitForValue(t, leaderResult, "canceled leader"); !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v, want context.Canceled", err)
	}
	result := waitForValue(t, waiterResult, "healthy waiter")
	if result.err != nil {
		t.Fatal(result.err)
	}
	assertCacheValues(t, result.values, values)
	if source.calls() != 2 {
		t.Fatalf("source GetNode calls = %d, want canceled leader plus healthy retry", source.calls())
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := wrapped.GetNode(canceledCtx, ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled memory-hit error = %v, want context.Canceled", err)
	}
	if source.calls() != 2 {
		t.Fatalf("canceled memory hit changed source calls to %d", source.calls())
	}
}

func TestConcurrentColdMissUsesOneSourceReadAndValidation(t *testing.T) {
	base := cacheTestBackends(t)
	counting := &commitCountingBackend{Backend: base[maltcid.BackendKindKZG]}
	backends := map[maltcid.BackendKind]commitment.Backend{maltcid.BackendKindKZG: counting}
	ref, values := cacheTestNode(t, backends, map[int]cid.Cid{17: cacheTestRoot(t, 0x83)})
	counting.commits.Store(0)
	counting.verifications.Store(0)
	cache, err := New(t.Context(), memory.New(), Config{MemoryBytes: 1 << 20, DiskPayloadBytes: 1 << 20, WriteQueue: 4}, backends)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	source := newGatedNodes(values, false)
	wrapped := cache.Wrap("scope-concurrent", source)

	const requests = 16
	results := make(chan error, requests)
	var entered sync.WaitGroup
	entered.Add(requests)
	for range requests {
		go func() {
			entered.Done()
			got, err := wrapped.GetNode(t.Context(), ref)
			if err == nil {
				assertCacheValues(t, got, values)
			}
			results <- err
		}()
	}
	entered.Wait()
	waitForSignal(t, source.started, "cold source read")
	close(source.release)
	for range requests {
		if err := waitForValue(t, results, "concurrent cache result"); err != nil {
			t.Fatal(err)
		}
	}
	if source.calls() != 1 {
		t.Fatalf("source GetNode calls = %d, want one singleflight read", source.calls())
	}
	if counting.commits.Load() != 0 {
		t.Fatal("cache recomputed a supplied commitment")
	}
	if got := counting.verifications.Load(); got != 1 {
		t.Fatalf("cache commitment validations = %d, want 1", got)
	}
}

type gatedNodes struct {
	*countingNodes
	started     chan struct{}
	release     chan struct{}
	cancelFirst bool
}

func newGatedNodes(values []commitment.Cell, cancelFirst bool) *gatedNodes {
	return &gatedNodes{
		countingNodes: &countingNodes{values: values},
		started:       make(chan struct{}),
		release:       make(chan struct{}),
		cancelFirst:   cancelFirst,
	}
}

func (t *gatedNodes) GetNode(ctx context.Context, _ maltcid.NodeRef) ([]commitment.Cell, error) {
	t.mu.Lock()
	t.gets++
	call := t.gets
	t.mu.Unlock()
	if call == 1 {
		close(t.started)
		if t.cancelFirst {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.release:
		}
	}
	return commitment.CloneCells(t.values), nil
}

type commitCountingBackend struct {
	commitment.Backend
	commits       atomic.Uint64
	verifications atomic.Uint64
}

func (b *commitCountingBackend) Commit(values []commitment.Cell) (commitment.Value, error) {
	b.commits.Add(1)
	return b.Backend.Commit(values)
}

func waitForSignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}

func waitForValue[T any](t *testing.T, values <-chan T, name string) T {
	t.Helper()
	select {
	case value := <-values:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", name)
		var zero T
		return zero
	}
}

var _ materializer.NodeLookup = (*gatedNodes)(nil)

func (b *commitCountingBackend) ProfileID() maltcid.ProfileID { return maltcid.KZG4096 }
func (b *commitCountingBackend) PrepareOpening(root commitment.Value, cells []commitment.Cell) (commitment.Opening, error) {
	return b.Backend.(commitment.PreparedProver).PrepareOpening(root, cells)
}
func (b *commitCountingBackend) VerifyIndex(root commitment.Value, index uint64, value commitment.Cell, proof []byte) (bool, error) {
	b.verifications.Add(1)
	return b.Backend.VerifyIndex(root, index, value, proof)
}
