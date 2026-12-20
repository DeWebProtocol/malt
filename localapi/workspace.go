package localapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/policy"
	"github.com/dewebprotocol/malt-client/workspace"
)

// Workspace is a handle to an existing daemon plan. The daemon resolves
// current configuration on each operation. Prefer a stable plan ID.
type Workspace struct {
	client *Client
	route  string
}

func (c *Client) Workspace(selector string) (*Workspace, error) {
	if selector == "" || selector == "." || selector == ".." || strings.TrimSpace(selector) != selector ||
		len(selector) > 128 || strings.ContainsAny(selector, "\r\n\x00") {
		return nil, fmt.Errorf("invalid workspace selector")
	}
	return &Workspace{client: c, route: "/v1/workspaces/" + url.PathEscape(selector) + "/"}, nil
}

// WorkspaceStatus separates the installed base from the last observed tip.
// Conflicts names local stashes. RemoteConflicts also covers other devices.
type WorkspaceStatus struct {
	BucketID        string               `json:"bucket_id"`
	Branch          string               `json:"branch"`
	Policy          policy.Profile       `json:"policy"`
	Base            bucketsync.Head      `json:"base"`
	Remote          bucketsync.Head      `json:"remote"`
	Refs            *nodeapi.RefSnapshot `json:"refs,omitempty"`
	RemoteConflicts []string             `json:"remote_conflict_branches,omitempty"`
	LocalRoot       string               `json:"local_root,omitempty"`
	LocalCommit     string               `json:"local_commit,omitempty"`
	Accepted        string               `json:"accepted_root,omitempty"`
	Pending         bool                 `json:"pending"`
	CheckoutPending bool                 `json:"checkout_pending,omitempty"`
	Conflicts       []string             `json:"conflict_branches,omitempty"`
	ConflictVersion string               `json:"conflict_version,omitempty"`
	Changes         []workspace.Change   `json:"changes"`
}

type FetchResult struct {
	bucketsync.Head
	Refs *nodeapi.RefSnapshot `json:"refs"`
}

// WorkspaceResult projects the public operation fields of a plan result.
// Inspect Push.Result and Push.FetchError before retrying failed work.
type WorkspaceResult struct {
	PlanID          string                 `json:"plan_id"`
	Branch          string                 `json:"branch"`
	Base            bucketsync.Head        `json:"base"`
	LocalRoot       string                 `json:"local_root,omitempty"`
	LocalCommit     string                 `json:"local_commit,omitempty"`
	CandidateRoot   string                 `json:"candidate_root"`
	Pending         bool                   `json:"pending,omitempty"`
	CheckoutPending bool                   `json:"checkout_pending,omitempty"`
	Skipped         bool                   `json:"skipped,omitempty"`
	Push            bucketsync.PushOutcome `json:"push"`
}

func (w *Workspace) Status(ctx context.Context) (WorkspaceStatus, error) {
	var status WorkspaceStatus
	if err := w.client.do(ctx, http.MethodGet, w.route+"status", http.StatusOK, nil, &status); err != nil {
		return WorkspaceStatus{}, err
	}
	if status.BucketID == "" || status.Branch == "" || status.Policy.Name == "" {
		return WorkspaceStatus{}, fmt.Errorf("incomplete workspace status")
	}
	if status.Refs != nil {
		if err := status.Refs.Validate(status.BucketID, 0); err != nil {
			return WorkspaceStatus{}, err
		}
	}
	return status, nil
}

func (w *Workspace) Diff(ctx context.Context) ([]workspace.Change, error) {
	var changes []workspace.Change
	err := w.client.do(ctx, http.MethodGet, w.route+"diff", http.StatusOK, nil, &changes)
	return changes, err
}

func (w *Workspace) Policy(ctx context.Context) (policy.Profile, error) {
	var p policy.Profile
	if err := w.client.do(ctx, http.MethodGet, w.route+"policy", http.StatusOK, nil, &p); err != nil {
		return policy.Profile{}, err
	}
	if p.Name == "" || p.Options.Validate() != nil {
		return policy.Profile{}, fmt.Errorf("invalid workspace policy")
	}
	return p, nil
}

// Fetch refreshes tracking refs only. The daemon uses its persisted cursor
// when contacting the remote and always returns the complete snapshot here.
func (w *Workspace) Fetch(ctx context.Context) (FetchResult, error) {
	var next FetchResult
	if err := w.client.do(ctx, http.MethodPost, w.route+"fetch", http.StatusOK, struct{}{}, &next); err != nil {
		return FetchResult{}, err
	}
	if next.Refs == nil || len(next.Refs.Branches) == 0 {
		return FetchResult{}, fmt.Errorf("missing workspace refs")
	}
	if err := next.Refs.Validate(next.Refs.Branches[0].DatasetID, 0); err != nil {
		return FetchResult{}, err
	}
	return next, nil
}

func (w *Workspace) Branches(ctx context.Context) (*nodeapi.RefSnapshot, error) {
	next, err := w.Fetch(ctx)
	return next.Refs, err
}

// Watch delivers an initial snapshot and changes across the Bucket. Polls
// are serial, and the callback can stop the watch by returning an error.
func (w *Workspace) Watch(ctx context.Context, interval time.Duration, notify func(FetchResult) error) error {
	if interval <= 0 || notify == nil {
		return fmt.Errorf("watch requires a positive interval and callback")
	}
	var bucket string
	var revision uint64
	var head bucketsync.Head
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		next, err := w.Fetch(ctx)
		if err != nil {
			return err
		}
		if id := next.Refs.Branches[0].DatasetID; id != bucket || next.Refs.Revision != revision || next.Head != head {
			bucket, revision, head = id, next.Refs.Revision, next.Head
			if err := notify(next); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func (w *Workspace) update(ctx context.Context, action string, body any) (*WorkspaceResult, error) {
	var result *WorkspaceResult
	err := w.client.do(ctx, http.MethodPost, w.route+action, http.StatusOK, body, &result)
	if err != nil {
		var failure *Error
		if errors.As(err, &failure) && len(failure.Result) > 0 {
			if decodeErr := json.Unmarshal(failure.Result, &result); decodeErr != nil {
				return nil, errors.Join(err, decodeErr)
			}
			return result, err
		}
		return nil, err
	}
	if result == nil || result.PlanID == "" {
		return nil, fmt.Errorf("missing workspace operation result")
	}
	return result, nil
}

func (w *Workspace) Commit(ctx context.Context, message string) (*WorkspaceResult, error) {
	return w.update(ctx, "commit", map[string]string{"message": message})
}

func (w *Workspace) Push(ctx context.Context) (*WorkspaceResult, error) {
	return w.update(ctx, "push", struct{}{})
}

func (w *Workspace) Pull(ctx context.Context) (*WorkspaceResult, error) {
	return w.update(ctx, "pull", struct{}{})
}

// Checkout selects the exact observed Head and requires prior local acceptance.
func (w *Workspace) Checkout(ctx context.Context, expected bucketsync.Head) (*WorkspaceResult, error) {
	return w.update(ctx, "checkout", expected)
}

// Merge requires the ConflictVersion reviewed by the caller in Status.
func (w *Workspace) Merge(ctx context.Context, expected, message string) (*WorkspaceResult, error) {
	if expected == "" {
		return nil, fmt.Errorf("merge requires the expected conflict version")
	}
	return w.update(ctx, "merge", map[string]string{"expected_conflict": expected, "message": message})
}

type Resolution string

const (
	Manual     Resolution = "manual"
	KeepLocal  Resolution = "keep-local"
	KeepRemote Resolution = "keep-remote"
)

// Resolve applies the choice only to the reviewed ConflictVersion.
func (w *Workspace) Resolve(ctx context.Context, expected string, choice Resolution, message string) (*WorkspaceResult, error) {
	if expected == "" {
		return nil, fmt.Errorf("resolve requires the expected conflict version")
	}
	if choice != Manual && choice != KeepLocal && choice != KeepRemote {
		return nil, fmt.Errorf("invalid conflict resolution")
	}
	return w.update(ctx, "resolve", map[string]string{"expected_conflict": expected, "resolution": string(choice), "message": message})
}

func (w *Workspace) CreateBranch(ctx context.Context, name, commit string) (nodeapi.ObservedHead, error) {
	var ref nodeapi.ObservedHead
	request := map[string]string{"name": name, "from_commit": commit}
	if err := w.client.do(ctx, http.MethodPost, w.route+"branch", http.StatusOK, request, &ref); err != nil {
		return nodeapi.ObservedHead{}, err
	}
	if err := nodeapi.ValidateObservedHead(ref.DatasetID, name, ref); err != nil || ref.Kind != "explicit" || commit == "" || ref.CommitID != commit {
		return nodeapi.ObservedHead{}, fmt.Errorf("invalid created workspace branch")
	}
	return ref, nil
}
