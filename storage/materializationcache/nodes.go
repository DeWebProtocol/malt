package materializationcache

import (
	"context"
	"github.com/dewebprotocol/malt-core/auth/arcset/materializer"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/maltcid"
)

// Wrap caches typed authentication nodes within one execution scope. Storage
// row encodings and all other ArcTable capabilities stay in the source adapter.
func (c *Cache) Wrap(scope string, next materializer.NodeLookup) materializer.NodeLookup {
	return &nodes{source: next, cache: c, scope: scope}
}

type nodes struct {
	source materializer.NodeLookup
	cache  *Cache
	scope  string
}

func (n *nodes) GetNode(ctx context.Context, ref maltcid.NodeRef) ([]commitment.Cell, error) {
	return n.cache.fetch(ctx, n.source, n.scope, ref)
}
