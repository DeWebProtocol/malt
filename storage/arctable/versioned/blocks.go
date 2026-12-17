package versioned

import (
	"context"
	"errors"
	"fmt"

	"github.com/dewebprotocol/malt-client/storage/arctable/lineage"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

func (e *ArcTable) readBlock(ctx context.Context, namespace string, root cid.Cid) (lineage.Block, bool, error) {
	raw, err := e.kv.Get(ctx, e.lineageKey(namespace, root))
	if errors.Is(err, kvstore.ErrNotFound) {
		return lineage.Block{}, false, nil
	}
	if err != nil {
		return lineage.Block{}, false, fmt.Errorf("read lineage block: %w", err)
	}
	block, err := lineage.Decode(raw)
	if err != nil {
		return lineage.Block{}, false, fmt.Errorf("decode lineage block: %w", err)
	}
	return block, true, nil
}

// readLayer reads a single immutable block or an exact-root complete view.
// nil paths requests enumeration; non-nil paths keeps Head/Snapshot point reads
// selective. Callers hold the namespace view lease for the entire operation.
func (e *ArcTable) readLayer(ctx context.Context, namespace string, root cid.Cid, paths []arcset.Path) (lineage.Block, bool, error) {
	view, complete, err := e.completeView(ctx, namespace, root)
	if err != nil {
		return lineage.Block{}, false, err
	}
	if !complete {
		block, _, err := e.readBlock(ctx, namespace, root)
		return block, false, err
	}
	if view.Packed {
		return e.readPacked(ctx, namespace, root)
	}
	prefix, err := view.rowPrefix(namespace, root)
	if err != nil {
		return lineage.Block{}, false, err
	}
	layer := lineage.Block{Arcs: map[arcset.Path]cid.Cid{}}
	put := func(path arcset.Path, value []byte) error {
		if len(value) == 0 {
			layer.Arcs[path] = cid.Undef
			return nil
		}
		target, err := cid.Cast(value)
		if err != nil {
			return fmt.Errorf("invalid complete arc CID: %w", err)
		}
		layer.Arcs[path] = target
		return nil
	}
	if paths == nil {
		err = e.visitViewRows(ctx, prefix, func(key, value []byte) error {
			return put(arcset.Path(key[len(prefix):]), value)
		})
	} else if len(paths) == 1 {
		var value []byte
		value, err = e.views.Get(ctx, append(prefix, paths[0].String()...))
		if errors.Is(err, kvstore.ErrNotFound) {
			err = nil
		} else if err == nil {
			err = put(paths[0], value)
		}
	} else {
		keys := make([][]byte, len(paths))
		for i, path := range paths {
			keys[i] = append(append([]byte(nil), prefix...), path.String()...)
		}
		var values map[string][]byte
		values, err = e.views.BatchGet(ctx, keys)
		if err == nil {
			for i, key := range keys {
				if value, ok := values[string(key)]; ok {
					if err = put(paths[i], value); err != nil {
						break
					}
				}
			}
		}
	}
	return layer, true, err
}
