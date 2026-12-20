package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/internal/filelock"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/policy"
	encryptedfs "github.com/dewebprotocol/malt-client/unixfs/encrypted"
	model "github.com/dewebprotocol/malt-client/unixfs/model"
	"github.com/dewebprotocol/malt-client/workspace"
	cid "github.com/ipfs/go-cid"
)

// WorkspaceStatus distinguishes the installed or committed tree, the remote
// tracking ref, and the local authority to install a given root.
type WorkspaceStatus struct {
	Policy          policy.Profile       `json:"policy"`
	BucketID        string               `json:"bucket_id"`
	Branch          string               `json:"branch"`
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

func (s *PlanService) profile() string {
	if s.plan.Plain() {
		return "unixfs:" + s.plan.Layout
	}
	return encryptedfs.ProfileID
}

func indexTree(ctx context.Context, root *os.Root, name string, plain bool) (string, workspace.Tree, error) {
	return indexSelection(ctx, root, name, plain, nil)
}

func indexSelection(ctx context.Context, root *os.Root, name string, plain bool, include func(string) bool) (string, workspace.Tree, error) {
	tree := make(workspace.Tree)
	chunkSize := 0
	if plain {
		chunkSize = model.DefaultChunkSize
	}
	fingerprint, err := visitSelection(ctx, root, name, include, func(path string, info os.FileInfo, reader io.Reader) error {
		if !utf8.ValidString(path) {
			return fmt.Errorf("path cannot be represented in the workspace index")
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := root.Readlink(path)
			if err != nil {
				return err
			}
			reader = strings.NewReader(target)
		}
		entry, err := workspace.ChunkedFile(info, reader, chunkSize)
		if err != nil {
			return err
		}
		tree[filepath.ToSlash(path)] = entry
		return nil
	})
	return fingerprint, tree, err
}

func (s *PlanService) scan(ctx context.Context, p planProjection) (map[string]string, workspace.Index, error) {
	fingerprints := make(map[string]string)
	index := make(workspace.Index)
	for _, b := range s.plan.Bindings {
		if err := ValidateSource(b.Source, s.protected); err != nil {
			return nil, nil, err
		}
		root, name, err := openPinnedSource(b.Source)
		if err != nil {
			return nil, nil, err
		}
		fp, tree, err := indexSelection(ctx, root, name, s.plan.Plain(), p.views[b.ID].filter())
		if err = errors.Join(err, root.Close()); err != nil {
			return nil, nil, fmt.Errorf("scan binding %s: %w", b.Name, err)
		}
		fingerprints[b.ID] = fp
		index[b.ID] = tree
	}
	return fingerprints, index, nil
}

// Plan-wide exclusion is shared with scheduled backups and conflict handling.
func (s *PlanService) lockWorkspace() (func(), error) {
	s.mu.Lock()
	unlock, err := filelock.Acquire(s.lockPath, 10*time.Second)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	release := func() { _ = unlock(); s.mu.Unlock() }
	if s.checkPolicy != nil {
		if err := s.checkPolicy(s.Policy()); err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
}

func (s *PlanService) indexDir() string { return s.lockPath + ".index" }

func (s *PlanService) WorkspaceStatus(ctx context.Context) (WorkspaceStatus, error) {
	var state WorkspaceStatus
	unlock, err := s.lockWorkspace()
	if err != nil {
		return state, err
	}
	defer unlock()
	refs, err := s.sync.Status()
	if err != nil {
		return state, err
	}
	state.Policy = s.Policy()
	state.BucketID, state.Branch = s.plan.BucketID, s.plan.Branch
	state.Base, state.Remote = refs.Base, refs.Remote
	state.ConflictVersion = s.conflictVersion(refs)
	state.Refs, state.RemoteConflicts = refs.Refs, refs.RemoteConflicts()
	last, err := s.lastBackup()
	if err != nil {
		return state, err
	}
	pending, err := s.history.Pending()
	if err != nil {
		return state, err
	}
	if pending != nil {
		last = &pending.Result
		state.Pending = pending.Result.Push.Result.Status != "branched"
	} else {
		// Status must compare against the installed tree even if the last
		// sync stopped before recording its new base in plan history.
		if err := s.resumeInstalledCheckout(last); err != nil {
			return state, err
		}
	}
	state.LocalRoot, state.LocalCommit = last.LocalRoot, last.LocalCommit
	state.CheckoutPending = last.CheckoutPending
	if state.LocalRoot == state.Base.Root {
		state.LocalCommit = state.Base.CommitID
	}
	for _, stash := range refs.Stashes {
		if stash.Status == "branched" {
			state.Conflicts = append(state.Conflicts, stash.Branch)
		}
		if stash.CandidateRoot == state.LocalRoot && stash.SignedCommit != nil {
			state.LocalCommit = stash.SignedCommit.ID
		}
	}
	if root, e := s.roots.AcceptedRoot(PlanRootAlias(s.plan.BucketID, s.plan.Branch)); e == nil && root.Defined() {
		state.Accepted = root.String()
	}
	old, err := workspace.Load(s.indexDir(), last.IndexID)
	if err != nil {
		return state, err
	}
	projection, err := s.inspect(ctx, old)
	if err != nil {
		return state, err
	}
	_, current, err := s.scan(ctx, projection)
	if err != nil {
		return state, err
	}
	state.Changes = old.Diff(current, s.plan.Plain())
	return state, nil
}

// FetchResult keeps the selected branch generation distinct from the
// generation of the complete set of remote refs.
type FetchResult struct {
	bucketsync.Head
	Refs *nodeapi.RefSnapshot `json:"refs,omitempty"`
}

// Fetch only moves tracking refs. Installation and acceptance are separate.
func (s *PlanService) Fetch(ctx context.Context) (FetchResult, error) {
	unlock, err := s.lockWorkspace()
	if err != nil {
		return FetchResult{}, err
	}
	defer unlock()
	return s.fetchLocked(ctx)
}

func (s *PlanService) fetchLocked(ctx context.Context) (FetchResult, error) {
	refs, err := s.sync.Observe(ctx)
	if err != nil {
		return FetchResult{}, err
	}
	head := refs.Remote
	if err := s.recordTrackingHead(head); err != nil {
		return FetchResult{}, err
	}
	return FetchResult{Head: head, Refs: refs.Refs}, nil
}

func (s *PlanService) recordTrackingHead(head bucketsync.Head) error {
	if head.Root == "" {
		return nil
	}
	root, err := cid.Parse(head.Root)
	if err != nil {
		return err
	}
	return s.recordObservation(head, root)
}

func (s *PlanService) recordObservation(head bucketsync.Head, root cid.Cid) error {
	alias := PlanRootAlias(s.plan.BucketID, s.plan.Branch)
	return s.roots.ObserveHead(alias, observationSource(s.plan.BucketID), s.plan.BucketID, s.plan.Branch, head.CommitID, root, head.Revision)
}

// Commit freezes the exact signed snapshot before any upload. An outstanding
// commit is never replaced by a later working-tree scan.
func (s *PlanService) Commit(ctx context.Context, message string) (*Result, error) {
	if err := s.allowPublish(); err != nil {
		return nil, err
	}
	return s.backup(ctx, message, localCommit)
}

// Push rechecks local rules but can only replay the frozen request.
func (s *PlanService) Push(ctx context.Context) (*Result, error) {
	if err := s.allowPublish(); err != nil {
		return nil, err
	}
	unlock, err := s.lockWorkspace()
	if err != nil {
		return nil, err
	}
	defer unlock()
	pending, err := s.history.Pending()
	if err != nil {
		return nil, err
	}
	if pending == nil {
		return nil, fmt.Errorf("no local commit to push")
	}
	result, err := s.retryPending(ctx, *pending)
	s.trackPublication(result)
	return result, err
}

func (s *PlanService) trackPublication(result *Result) {
	if result != nil && result.Push.Observed != nil {
		if observeErr := s.recordTrackingHead(result.Push.Observed.Remote); observeErr != nil {
			result.Push.FetchError = observeErr.Error()
		}
	}
}

// Event silence is a hint to skip a no-op poll, never permission to mutate
// files. A changed ref goes through the regular scan and checkout path.
func (s *PlanService) pollUnchanged(ctx context.Context) (*Result, error) {
	for _, path := range []string{s.syncTransactionPath(), s.syncTransactionPath() + ".installed", s.restoreTransactionPath()} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if pending, err := s.history.Pending(); err != nil || pending != nil {
		return nil, err
	}
	last, err := s.lastBackup()
	if err != nil || last.LocalRoot == "" || last.IndexID == "" || last.ForceSnapshot || last.CheckoutPending {
		return nil, err
	}
	if fp, err := s.manifestFingerprint(); err != nil || fp != last.ManifestFingerprint {
		return nil, err
	}
	refs, err := s.sync.Observe(ctx)
	if err != nil {
		return nil, err
	}
	if !refs.Initialized || len(refs.Stashes) != 0 || refs.Base != refs.Remote || refs.Base.Root != last.LocalRoot {
		return nil, nil
	}
	candidate, err := rootCID(last.CandidateRoot)
	if err != nil {
		return nil, err
	}
	if _, err = s.checkObservedRoot(refs, candidate); err != nil {
		return nil, err
	}
	if !workspace.IdlePoll(ctx, s.plan.ID) {
		return nil, nil
	}
	last.Skipped = true
	last.ChangedBindings = nil
	last.Push = bucketsync.PushOutcome{}
	last.EncryptedBytes = 0
	last.CompletedAt = time.Now().UTC()
	return last, s.history.RecordResult(s.plan.ID, *last)
}
