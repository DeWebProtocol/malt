package arctable

import (
	"context"
	"testing"

	"github.com/dewebprotocol/malt-client/storage/arctable/bloom"
	"github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
)

type contextMarker struct{}

type contextProbeKV struct {
	kvstore.KVStore
	sawMarker bool
}

func (p *contextProbeKV) Get(ctx context.Context, key []byte) ([]byte, error) {
	if ctx != nil && ctx.Value(contextMarker{}) == "expected" {
		p.sawMarker = true
	}
	return p.KVStore.Get(ctx, key)
}

func TestBloomFilterManagerPropagatesContext(t *testing.T) {
	probe := &contextProbeKV{KVStore: memory.New()}
	manager := NewBloomFilterManager(bloom.NewBloomCache(probe, 1))
	ctx := context.WithValue(t.Context(), contextMarker{}, "expected")

	manager.MightContain(ctx, "namespace", "path")
	if !probe.sawMarker {
		t.Fatal("Bloom lookup did not propagate the caller context to KVStore")
	}
}
