package versioned

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/keyspace"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

// Slot zero names a packed Root. Positive slots hold per-binding rows.
type headView struct {
	Root string `json:"root"`
	Slot uint64 `json:"slot"`
}

type materializedHead struct {
	Revision uint64     `json:"revision"`
	Current  string     `json:"@current"`
	NextSlot uint64     `json:"next_slot"`
	Views    []headView `json:"views"`
}

var _ arctable.HeadArcTable = (*ArcTable)(nil)

// MaterializedHeadState returns the durable @current marker, including release
// tombstones. A missing head has the zero state.
func (e *ArcTable) MaterializedHeadState(ctx context.Context, namespace, name string) (arctable.HeadState, error) {
	// A retry may arrive after the HEAD commit but before file reclamation.
	release, err := completeViewLocks.acquire(ctx, namespace, e.scope != nil && namespace == e.scope.namespace)
	if err != nil {
		return arctable.HeadState{}, err
	}
	defer release()
	if err := e.prepareViews(ctx, namespace); err != nil {
		return arctable.HeadState{}, err
	}
	head, err := e.loadHead(ctx, namespace, name)
	if err != nil {
		return arctable.HeadState{}, err
	}
	state := arctable.HeadState{Revision: head.Revision}
	if head.Current != "" {
		state.Root, err = cid.Decode(head.Current)
	}
	return state, err
}

func (e *ArcTable) loadHead(ctx context.Context, namespace, name string) (materializedHead, error) {
	var head materializedHead
	raw, err := e.views.Get(ctx, keyspace.MaterializedHeadKey(namespace, name))
	if errors.Is(err, kvstore.ErrNotFound) {
		return head, nil
	}
	if err != nil {
		return head, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&head); err != nil {
		return head, err
	}
	if head.Revision == 0 {
		return head, fmt.Errorf("invalid head revision")
	}
	roots, slots := map[string]bool{}, map[uint64]bool{}
	for _, view := range head.Views {
		if _, err := cid.Decode(view.Root); err != nil {
			return head, err
		}
		if roots[view.Root] || (view.Slot == 0 && (e.scope == nil || namespace != e.scope.namespace)) || (view.Slot != 0 && slots[view.Slot]) || view.Slot > head.NextSlot {
			return head, fmt.Errorf("invalid head view index")
		}
		roots[view.Root], slots[view.Slot] = true, true
	}
	if (head.Current == "" && len(head.Views) != 0) || (head.Current != "" && !roots[head.Current]) {
		return head, fmt.Errorf("head @current has no complete view")
	}
	return head, nil
}

// SetMaterializedHead updates a head's own mutable rows in place. Canonical
// delta application, Root indexes and @current commit in one atomic batch under a
// namespace write lease; active readers cannot observe partial application.
func (e *ArcTable) SetMaterializedHead(ctx context.Context, namespace, name string, revision uint64, root cid.Cid, sets []arctable.RootArcSet) error {
	if name == "" || revision == 0 || !root.Defined() {
		return fmt.Errorf("head name, positive revision and Root are required")
	}
	return e.replaceHead(ctx, namespace, name, revision, root, sets)
}

// DeleteMaterializedHead keeps a revision tombstone against stale setters.
func (e *ArcTable) DeleteMaterializedHead(ctx context.Context, namespace, name string, revision uint64) error {
	if name == "" || revision == 0 {
		return fmt.Errorf("head name and positive revision are required")
	}
	return e.replaceHead(ctx, namespace, name, revision, cid.Undef, nil)
}

func (e *ArcTable) replaceHead(ctx context.Context, namespace, name string, revision uint64, root cid.Cid, sets []arctable.RootArcSet) (err error) {
	release, err := completeViewLocks.acquire(ctx, namespace, true)
	if err != nil {
		return err
	}
	defer release()
	if err = e.prepareViews(ctx, namespace); err != nil {
		return err
	}
	defer e.trackViewFailure(namespace, &err)
	previous, err := e.loadHead(ctx, namespace, name)
	if err != nil {
		return err
	}
	current := ""
	if root.Defined() {
		current = root.String()
	}
	if previous.Revision > revision {
		return nil
	}
	if previous.Revision == revision {
		if previous.Current != current {
			return fmt.Errorf("materialized head revision identifies a different Root")
		}
		return nil
	}
	selected := make(map[string]bool, len(sets))
	for _, set := range sets {
		if selected[set.Root.String()] {
			return fmt.Errorf("duplicate head Root")
		}
		if err := e.requireCompleteRoot(ctx, namespace, set.Root, set.Arcs); err != nil {
			return err
		}
		selected[set.Root.String()] = true
	}
	if root.Defined() && !selected[current] {
		return fmt.Errorf("head view does not include its Root")
	}
	if !root.Defined() && len(sets) != 0 {
		return fmt.Errorf("deleted head cannot retain views")
	}

	next := materializedHead{Revision: revision, Current: current, NextSlot: previous.NextSlot}
	old := make(map[string]headView, len(previous.Views))
	used := make(map[uint64]bool, len(sets))
	for _, view := range previous.Views {
		if view.Slot != 0 {
			old[view.Root] = view
		}
		// Reserve exact matches before looking for lineage predecessors. A Root
		// can remain reachable while a new child version is added beside it.
		if selected[view.Root] {
			used[view.Slot] = true
		}
	}
	batch := e.views.Batch()
	defer batch.Cancel()
	var retired []cid.Cid
	for _, set := range sets {
		index, exists, err := e.completeView(ctx, namespace, set.Root)
		if err != nil {
			return err
		}
		if !exists {
			index.Packed, err = e.pack(ctx, namespace, set.Root, set.Arcs)
			if err != nil {
				return err
			}
		}
		view, exact := old[set.Root.String()]
		if !index.Packed && !exact {
			versions, predecessor, found, err := e.headLineage(ctx, namespace, set.Root, old, used)
			if err != nil {
				return err
			}
			if found {
				view = predecessor
				if err := e.applyHeadDeltas(ctx, batch, namespace, name, view.Slot, versions); err != nil {
					return err
				}
			} else {
				// A checkout or branch switch can leave the old physical lineage.
				// Reconcile against the complete target, reusing an unselected slot.
				for _, candidate := range previous.Views {
					if candidate.Slot != 0 && !used[candidate.Slot] {
						view = candidate
						break
					}
				}
				if view.Slot == 0 {
					if next.NextSlot == math.MaxUint64 {
						return fmt.Errorf("head slot counter exhausted")
					}
					next.NextSlot++
					view.Slot = next.NextSlot
				}
				if err := e.replaceViewRows(ctx, batch, keyspace.HeadArcPrefix(namespace, name, view.Slot), set.Arcs); err != nil {
					return err
				}
			}
		}
		used[view.Slot] = true
		view.Root = set.Root.String()
		next.Views = append(next.Views, view)
		owner := headOwner{Name: name, Slot: view.Slot}
		position := slices.IndexFunc(index.Heads, func(value headOwner) bool { return value.Name == name })
		changed := position < 0
		if position < 0 {
			index.Heads = append(index.Heads, owner)
			slices.SortFunc(index.Heads, func(a, b headOwner) int { return strings.Compare(a.Name, b.Name) })
		} else if index.Heads[position] != owner {
			index.Heads[position] = owner
			changed = true
		}
		if changed {
			if err := putJSON(batch, keyspace.CompleteViewKey(namespace, set.Root), index); err != nil {
				return err
			}
		}
	}
	for _, view := range previous.Views {
		if !selected[view.Root] {
			oldRoot, err := cid.Decode(view.Root)
			if err != nil {
				return err
			}
			index, exists, err := e.completeView(ctx, namespace, oldRoot)
			if err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("materialized head refers to missing complete view")
			}
			index.Heads = slices.DeleteFunc(index.Heads, func(head headOwner) bool { return head.Name == name })
			if index.Packed && !index.Snapshot && len(index.Heads) == 0 {
				retired = append(retired, oldRoot)
			}
			if err := retainViewIndex(batch, namespace, oldRoot, index); err != nil {
				return err
			}
		}
		if view.Slot != 0 && !used[view.Slot] {
			if err := e.deleteViewRows(ctx, batch, keyspace.HeadArcPrefix(namespace, name, view.Slot)); err != nil {
				return err
			}
		}
	}
	if err := putJSON(batch, keyspace.MaterializedHeadKey(namespace, name), next); err != nil {
		return err
	}
	if err := batch.Commit(ctx); err != nil {
		return err
	}
	for _, obsolete := range retired {
		if err := e.scope.packed.Delete(ctx, obsolete); err != nil {
			return err
		}
	}
	return nil
}

// headLineage walks from the target back to a reusable @current view. The
// returned versions are newest first; no published commit-DAG ancestry is assumed.
func (e *ArcTable) headLineage(ctx context.Context, namespace string, target cid.Cid, old map[string]headView, used map[uint64]bool) ([]cid.Cid, headView, bool, error) {
	if len(old) == 0 {
		return nil, headView{}, false, nil
	}
	var versions []cid.Cid
	seen := map[string]bool{}
	for target.Defined() {
		if err := ctx.Err(); err != nil {
			return nil, headView{}, false, err
		}
		if seen[target.KeyString()] {
			return nil, headView{}, false, ErrVersionChainCycle
		}
		seen[target.KeyString()] = true
		if view, ok := old[target.String()]; ok && !used[view.Slot] {
			return versions, view, true, nil
		}
		versions = append(versions, target)
		parent, present, err := e.parentVersion(ctx, namespace, target)
		if err != nil {
			return nil, headView{}, false, err
		}
		if !present {
			break
		}
		target = parent
	}
	return nil, headView{}, false, nil
}

func (e *ArcTable) applyHeadDeltas(ctx context.Context, batch kvstore.Batch, namespace, name string, slot uint64, versions []cid.Cid) error {
	// Coalesce newest-first so a path modified repeatedly is written only once.
	changes := map[string][]byte{}
	for _, version := range versions {
		block, exists, err := e.readBlock(ctx, namespace, version)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("missing lineage block for head replay: %s", version)
		}
		for path, target := range block.Arcs {
			if _, exists := changes[path.String()]; !exists {
				changes[path.String()] = target.Bytes()
			}
		}
	}
	paths := make([]string, 0, len(changes))
	for path := range changes {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		key := keyspace.HeadArcKey(namespace, name, slot, arcset.Path(path))
		if len(changes[path]) == 0 {
			if err := batch.Delete(key); err != nil {
				return err
			}
		} else {
			if _, err := cid.Cast(changes[path]); err != nil {
				return err
			}
			if err := batch.Put(key, changes[path]); err != nil {
				return err
			}
		}
	}
	return nil
}
