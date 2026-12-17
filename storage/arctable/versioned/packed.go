package versioned

import (
	"context"
	"errors"
	"fmt"

	"github.com/dewebprotocol/malt-client/storage/arctable/lineage"
	"github.com/dewebprotocol/malt-client/storage/arctable/packed"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

// Bound both point-read decoding and the bytes rewritten by a small edit.
const maxPackedBindings = 64

func (e *ArcTable) pack(ctx context.Context, namespace string, root cid.Cid, arcs arcset.ArcSet) (bool, error) {
	if e.scope == nil || namespace != e.scope.namespace || arcs.Len() > maxPackedBindings {
		return false, nil
	}
	rows, err := arcset.ToPathMap(arcs)
	if err != nil {
		return false, err
	}
	for path, target := range rows {
		if !target.Defined() {
			return false, fmt.Errorf("complete view contains tombstone at %s", path)
		}
	}
	raw, err := (lineage.Block{Arcs: rows}).MarshalBinary()
	if err != nil {
		return false, err
	}
	if len(raw) > packed.MaxBytes {
		return false, nil
	}
	return true, e.scope.packed.Put(ctx, root, raw)
}

func (e *ArcTable) readPacked(ctx context.Context, namespace string, root cid.Cid) (lineage.Block, bool, error) {
	raw, err := e.scope.packed.Get(ctx, root)
	if errors.Is(err, kvstore.ErrNotFound) {
		block, found, err := e.readBlock(ctx, namespace, root)
		if err == nil && !found {
			err = fmt.Errorf("missing lineage and packed ArcSet for Root %s", root)
		}
		return block, false, err
	}
	if err != nil {
		return lineage.Block{}, false, fmt.Errorf("read packed ArcSet %s: %w", root, err)
	}
	if len(raw) > packed.MaxBytes {
		return lineage.Block{}, false, fmt.Errorf("oversize packed ArcSet %s", root)
	}
	block, err := lineage.Decode(raw)
	if err != nil {
		return lineage.Block{}, false, err
	}
	if block.Parent.Defined() || len(block.Arcs) > maxPackedBindings {
		return lineage.Block{}, false, fmt.Errorf("invalid packed ArcSet %s", root)
	}
	for _, target := range block.Arcs {
		if !target.Defined() {
			return lineage.Block{}, false, fmt.Errorf("packed ArcSet %s contains deletion", root)
		}
	}
	return block, true, nil
}

// WalkPacked takes the same namespace lease as readers so measurement can
// inspect filenames and lengths while HEADs are advancing in other scopes.
func WalkPacked(ctx context.Context, namespace string, files packed.Store, visit func(cid.Cid, int64) error) error {
	release, err := completeViewLocks.acquire(ctx, namespace, false)
	if err != nil {
		return err
	}
	defer release()
	return files.Walk(ctx, visit)
}

// RecoverPacked reclaims files left before a HEAD commit or after its durable
// publication. Read leases span whole lookups and iterators.
func (e *ArcTable) RecoverPacked(ctx context.Context) error {
	if e.scope == nil {
		return nil
	}
	release, err := completeViewLocks.acquire(ctx, e.scope.namespace, true)
	if err != nil {
		return err
	}
	defer release()
	e.viewLock.sweepGeneration++
	return e.prepareViews(ctx, e.scope.namespace)
}

func (e *ArcTable) trackViewFailure(namespace string, err *error) {
	if *err != nil && e.scope != nil && e.scope.namespace == namespace {
		e.viewLock.sweepGeneration++
	}
}

func (e *ArcTable) prepareViews(ctx context.Context, namespace string) error {
	if e.scope == nil || namespace != e.scope.namespace {
		return nil
	}
	// A different handle may have published the visible index and received an
	// uncertain sync result. Every acknowledgment confirms the shared backend.
	if err := kvstore.ConfirmDurable(ctx, e.views); err != nil {
		return err
	}
	if e.sweptGeneration == e.viewLock.sweepGeneration {
		return nil
	}
	// A previous unlink may already be visible but its directory sync failed.
	if err := e.scope.packed.ConfirmDurable(ctx); err != nil {
		return err
	}
	var stale []cid.Cid
	err := e.scope.packed.Walk(ctx, func(root cid.Cid, _ int64) error {
		view, found, err := e.completeView(ctx, namespace, root)
		if err == nil && (!found || !view.Packed) {
			stale = append(stale, root)
		}
		return err
	})
	if err != nil {
		return err
	}
	for _, root := range stale {
		if err := e.scope.packed.Delete(ctx, root); err != nil {
			return err
		}
	}
	e.sweptGeneration = e.viewLock.sweepGeneration
	return nil
}
