package bucketsync

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/dewebprotocol/malt-client/nodeapi"
)

// RemoteConflicts reports open Bucket refs, including work by other devices.
// These are observations, never local stashes or instructions to merge.
func (w Workspace) RemoteConflicts() []string {
	var names []string
	if w.Refs != nil {
		for _, ref := range w.Refs.Branches {
			if ref.Kind == "conflict" && ref.State == "open" {
				names = append(names, ref.Name)
			}
		}
	}
	sort.Strings(names)
	return names
}

// fetchRefs never holds the state lock during a network operation. An intervening
// fetch may have installed a newer snapshot by the time this response arrives.
func (s *Service) fetchRefs(ctx context.Context, reader nodeapi.RefReader, advance bool, receipt *nodeapi.ApplyResult) (Workspace, error) {
	scope := reader.RefScope()
	if scope == "" {
		return Workspace{}, fmt.Errorf("missing remote ref scope")
	}
	before, err := s.Status()
	if err != nil {
		return Workspace{}, err
	}
	var since uint64
	if before.Refs != nil {
		since = before.Refs.Revision
	}
	update, err := reader.FetchRefs(ctx, since)
	if err != nil {
		return Workspace{}, err
	}
	if err := update.Validate(s.bucketID, since); err != nil {
		return Workspace{}, err
	}

	var result Workspace
	err = s.withState(advance || !update.Unchanged, func() error {
		w, err := s.mergeRefs(s.workspace(), scope, update)
		if err != nil {
			return err
		}
		if receipt != nil && !w.Refs.Covers(*receipt) {
			return fmt.Errorf("Bucket ref snapshot does not include published commit")
		}
		if advance {
			w.Initialized = true
			if !hasPending(w.Stashes) {
				if w.Base, err = monotonicHead(w.Base, w.Remote); err != nil {
					return err
				}
			}
		}
		if advance || !update.Unchanged {
			w.UpdatedAt = time.Now().UTC()
			s.state.Workspaces[s.stateKey] = w
		}
		result = cloneWorkspace(w)
		return nil
	})
	return result, err
}

// mergeRefs runs under the workspace lock for both fetch and push. A remote
// observation can advance independently of a locally installed edit base.
func (s *Service) mergeRefs(w Workspace, scope string, refs *nodeapi.RefSnapshot) (Workspace, error) {
	if w.Refs != nil && w.Refs.Revision >= refs.Revision {
		refs = w.Refs
	} else if refs.Unchanged {
		return w, fmt.Errorf("Bucket ref cache changed during fetch")
	}
	selected, err := refs.Head(s.branch)
	if err != nil {
		return w, err
	}
	head, err := headFromRef(selected)
	if err != nil {
		return w, err
	}
	if head.Revision < w.Remote.Revision {
		return w, fmt.Errorf("Bucket ref snapshot predates observed branch head")
	}
	if w.Remote, err = monotonicHead(w.Remote, head); err != nil {
		return w, err
	}
	w.Refs, w.RefScope = refs, scope
	return w, nil
}
