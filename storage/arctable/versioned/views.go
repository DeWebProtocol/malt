package versioned

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/keyspace"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

// Owners of a small exact Root share one packed value. Positive slots select
// a large view's independent per-binding rows.
type headOwner struct {
	Name string `json:"name"`
	Slot uint64 `json:"slot"`
}

type completeView struct {
	Packed   bool        `json:"packed,omitempty"`
	Snapshot bool        `json:"snapshot"`
	Heads    []headOwner `json:"heads"`
}

var _ arctable.SnapshotArcTable = (*ArcTable)(nil)

// CreateSnapshot pins a small shared value or copies independent large-view rows.
func (e *ArcTable) CreateSnapshot(ctx context.Context, namespace string, root cid.Cid, arcs arcset.ArcSet) (err error) {
	release, err := completeViewLocks.acquire(ctx, namespace, true)
	if err != nil {
		return err
	}
	defer release()
	if err = e.prepareViews(ctx, namespace); err != nil {
		return err
	}
	defer e.trackViewFailure(namespace, &err)
	if err := e.requireCompleteRoot(ctx, namespace, root, arcs); err != nil {
		return err
	}
	view, exists, err := e.completeView(ctx, namespace, root)
	if err != nil || view.Snapshot {
		return err
	}
	batch := e.views.Batch()
	defer batch.Cancel()
	if !exists {
		view.Packed, err = e.pack(ctx, namespace, root, arcs)
		if err != nil {
			return err
		}
	}
	if !view.Packed {
		if err := e.replaceViewRows(ctx, batch, keyspace.CompleteArcPrefix(namespace, root), arcs); err != nil {
			return err
		}
	}
	view.Snapshot = true
	if err := putJSON(batch, keyspace.CompleteViewKey(namespace, root), view); err != nil {
		return err
	}
	return batch.Commit(ctx)
}

func (e *ArcTable) DeleteSnapshot(ctx context.Context, namespace string, root cid.Cid) (err error) {
	release, err := completeViewLocks.acquire(ctx, namespace, true)
	if err != nil {
		return err
	}
	defer release()
	if err = e.prepareViews(ctx, namespace); err != nil {
		return err
	}
	defer e.trackViewFailure(namespace, &err)
	view, exists, err := e.completeView(ctx, namespace, root)
	if err != nil || !exists || !view.Snapshot {
		return err
	}
	batch := e.views.Batch()
	defer batch.Cancel()
	if !view.Packed {
		if err := e.deleteViewRows(ctx, batch, keyspace.CompleteArcPrefix(namespace, root)); err != nil {
			return err
		}
	}
	view.Snapshot = false
	if err := retainViewIndex(batch, namespace, root, view); err != nil {
		return err
	}
	if err := batch.Commit(ctx); err != nil {
		return err
	}
	if view.Packed && len(view.Heads) == 0 {
		return e.scope.packed.Delete(ctx, root)
	}
	return nil
}

func (e *ArcTable) requireCompleteRoot(ctx context.Context, namespace string, root cid.Cid, arcs arcset.ArcSet) error {
	if !root.Defined() || arcs == nil {
		return fmt.Errorf("complete Root and ArcSet are required")
	}
	present, err := e.HasMaterializedRoot(ctx, namespace, root)
	if err != nil {
		return err
	}
	if !present {
		return fmt.Errorf("Root has no canonical delta history")
	}
	return nil
}

// replaceViewRows computes a state diff for initialization or a non-descendant
// checkout. Unchanged rows in an existing slot need no rewrite.
func (e *ArcTable) replaceViewRows(ctx context.Context, batch kvstore.Batch, prefix []byte, arcs arcset.ArcSet) error {
	rows, err := arcset.ToPathMap(arcs)
	if err != nil {
		return err
	}
	for path, target := range rows {
		if !target.Defined() {
			return fmt.Errorf("complete view contains tombstone at %s", path)
		}
	}
	if err := e.visitViewRows(ctx, prefix, func(key, value []byte) error {
		path := arcset.Path(string(key[len(prefix):]))
		if target, ok := rows[path]; ok {
			if !bytes.Equal(target.Bytes(), value) {
				if err := batch.Put(key, target.Bytes()); err != nil {
					return err
				}
			}
			delete(rows, path)
			return nil
		}
		return batch.Delete(key)
	}); err != nil {
		return err
	}
	for _, path := range sortedArcPaths(rows) {
		if err := batch.Put(append(bytes.Clone(prefix), path.String()...), rows[path].Bytes()); err != nil {
			return err
		}
	}
	return nil
}

func (e *ArcTable) visitViewRows(ctx context.Context, prefix []byte, visit func([]byte, []byte) error) error {
	iter := e.views.NewIterator(ctx, prefix, kvstore.PrefixEnd(prefix))
	defer iter.Close()
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := iter.Key()
		if !bytes.HasPrefix(key, prefix) {
			return kvstore.ErrIteratorOutOfRange
		}
		if err := visit(bytes.Clone(key), bytes.Clone(iter.Value())); err != nil {
			return err
		}
	}
	return iter.Err()
}

func (e *ArcTable) deleteViewRows(ctx context.Context, batch kvstore.Batch, prefix []byte) error {
	return e.visitViewRows(ctx, prefix, func(key, _ []byte) error { return batch.Delete(key) })
}

func (e *ArcTable) completeView(ctx context.Context, namespace string, root cid.Cid) (completeView, bool, error) {
	raw, err := e.views.Get(ctx, keyspace.CompleteViewKey(namespace, root))
	if errors.Is(err, kvstore.ErrNotFound) {
		return completeView{}, false, nil
	}
	if err != nil {
		return completeView{}, false, err
	}
	var view completeView
	if err := json.Unmarshal(raw, &view); err != nil {
		return view, false, err
	}
	if !view.Snapshot && len(view.Heads) == 0 {
		return view, false, fmt.Errorf("unowned complete view")
	}
	if view.Packed && (e.scope == nil || namespace != e.scope.namespace) {
		return view, false, fmt.Errorf("packed view outside its scope")
	}
	return view, true, nil
}

// rowPrefix selects a large exact view under the namespace lease.
func (view completeView) rowPrefix(namespace string, root cid.Cid) ([]byte, error) {
	if view.Snapshot {
		return keyspace.CompleteArcPrefix(namespace, root), nil
	}
	for _, owner := range view.Heads {
		if owner.Name == "" || owner.Slot == 0 {
			return nil, fmt.Errorf("invalid head view pointer")
		}
		return keyspace.HeadArcPrefix(namespace, owner.Name, owner.Slot), nil
	}
	return nil, fmt.Errorf("complete view has no matching head @current")
}

func retainViewIndex(batch kvstore.Batch, namespace string, root cid.Cid, view completeView) error {
	if view.Snapshot || len(view.Heads) != 0 {
		return putJSON(batch, keyspace.CompleteViewKey(namespace, root), view)
	}
	return batch.Delete(keyspace.CompleteViewKey(namespace, root))
}

func putJSON(batch kvstore.Batch, key []byte, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return batch.Put(key, raw)
}
