package nodeapi

import (
	"context"
	"fmt"

	"github.com/dewebprotocol/malt-client/internal/bucketbranch"
)

// RefReader observes all refs in one dataset without downloading their objects.
// Zero requests a full snapshot. A non-zero cursor belongs to this dataset,
// independently of the generation of any individual branch.
type RefReader interface {
	// RefScope is a stable, non-secret identifier for the remote store.
	// A revision from another store cannot be used for a conditional read.
	RefScope() string
	FetchRefs(ctx context.Context, since uint64) (*RefSnapshot, error)
}

// RefSnapshot carries either the complete set of refs or a conditional hit.
// Observing refs does not authorize a checkout or establish trust in a Root.
type RefSnapshot struct {
	DefaultBranch string         `json:"default_branch,omitempty"`
	Revision      uint64         `json:"revision"`
	Unchanged     bool           `json:"unchanged,omitempty"`
	Branches      []ObservedHead `json:"branches,omitempty"`
}

// Validate checks the whole observation before any of it replaces a cached view.
func (r *RefSnapshot) Validate(datasetID string, since uint64) error {
	if r == nil || r.Revision == 0 || r.Revision < since {
		return fmt.Errorf("invalid or regressing dataset ref revision")
	}
	if r.Unchanged {
		if r.Revision != since || r.Branches != nil || r.DefaultBranch != "" {
			return fmt.Errorf("invalid unchanged dataset refs")
		}
		return nil
	}
	if r.Revision == since {
		return fmt.Errorf("unchanged dataset refs must not include a new snapshot")
	}
	seen := make(map[string]bool, len(r.Branches))
	for _, ref := range r.Branches {
		if seen[ref.Name] {
			return fmt.Errorf("duplicate dataset ref %q", ref.Name)
		}
		seen[ref.Name] = true
		if ref.Kind == "conflict" {
			if err := validateConflictRef(datasetID, ref); err != nil {
				return err
			}
		} else if err := ValidateObservedHead(datasetID, ref.Name, ref); err != nil {
			return err
		}
	}
	if r.DefaultBranch != "main" || !seen[r.DefaultBranch] {
		return fmt.Errorf("invalid default branch in dataset refs")
	}
	return nil
}

// Covers checks whether a validated snapshot includes a publication. A
// replay can legitimately return a newer tip than the immutable receipt.
func (r RefSnapshot) Covers(result ApplyResult) bool {
	var head, conflict bool
	for _, ref := range r.Branches {
		if ref.Name == result.Head.Name {
			head = ref.Revision > result.Head.Revision ||
				ref.Revision == result.Head.Revision && ref.CommitID == result.Head.CommitID && ref.Root == result.Head.Root
		}
		if b := result.Branch; b != nil && ref.Name == b.Name {
			conflict = ref.CommitID == b.CommitID && ref.Root == b.Root
		}
	}
	return head && (result.Branch == nil || conflict)
}

// Head selects a writable branch in a validated full snapshot.
func (r RefSnapshot) Head(branch string) (ObservedHead, error) {
	name, err := bucketbranch.RefName(branch)
	if err != nil {
		return ObservedHead{}, err
	}
	for _, ref := range r.Branches {
		if ref.Name == name {
			return ref, nil
		}
	}
	return ObservedHead{}, fmt.Errorf("dataset refs lack branch %q", name)
}
