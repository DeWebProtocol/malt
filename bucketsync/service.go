// Package bucketsync owns durable runtime-side Bucket synchronization state.
// It records local candidates before observing a remote head and never promotes
// a remote head into the separate trusted-root store.
package bucketsync

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dewebprotocol/malt-client/internal/bucketbranch"
	"github.com/dewebprotocol/malt-client/internal/filelock"
	"github.com/dewebprotocol/malt-client/internal/securefile"
	"github.com/dewebprotocol/malt-client/internal/strictjson"
	"github.com/dewebprotocol/malt-client/nodeapi"
	cid "github.com/ipfs/go-cid"
)

var (
	ErrNotInitialized = errors.New("Bucket workspace is not initialized; pull the Bucket head before producing local work")
	ErrNotStaged      = errors.New("Bucket candidate is not staged with its original base")
)

const bucketWorkspaceVersion = 3

type Remote = nodeapi.DatasetBranch

type Head struct {
	CommitID string `json:"commit_id,omitempty"`
	Root     string `json:"root,omitempty"`
	Revision uint64 `json:"revision"`
}

type Conflict struct {
	Coordinate string `json:"coordinate"`
	Base       string `json:"base,omitempty"`
	Local      string `json:"local,omitempty"`
	Remote     string `json:"remote,omitempty"`
}

type Stash struct {
	SignedCommit  *nodeapi.Commit `json:"signed_commit,omitempty"`
	ID            string          `json:"id"`
	PushID        string          `json:"push_id"`
	CandidateRoot string          `json:"candidate_root"`
	Base          Head            `json:"base"`
	ChangeSetCID  string          `json:"change_set_cid,omitempty"`
	Message       string          `json:"message,omitempty"`
	RequestFrozen bool            `json:"request_frozen"`
	Status        string          `json:"status"`
	Branch        string          `json:"branch,omitempty"`
	Conflicts     []Conflict      `json:"conflicts,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

type Workspace struct {
	SigningAuthor string               `json:"signing_author,omitempty"`
	BucketID      string               `json:"bucket_id"`
	Branch        string               `json:"branch"`
	Initialized   bool                 `json:"initialized"`
	Base          Head                 `json:"base"`
	Remote        Head                 `json:"remote"`
	Refs          *nodeapi.RefSnapshot `json:"refs,omitempty"`
	RefScope      string               `json:"ref_scope,omitempty"`
	Stashes       []Stash              `json:"stashes,omitempty"`
	UpdatedAt     time.Time            `json:"updated_at"`
}

type PushOutcome struct {
	// Observed is set only after reconciling the current push with a full
	// ref view. A saved result must never stand in for a fresh observation.
	Observed   *Workspace          `json:"-"`
	Result     nodeapi.ApplyResult `json:"result"`
	Workspace  Workspace           `json:"workspace"`
	FetchError string              `json:"fetch_error,omitempty"`
}

type persistedState struct {
	Version    int                  `json:"version"`
	Workspaces map[string]Workspace `json:"workspaces"`
}

type Service struct {
	mu       sync.Mutex
	path     string
	remote   Remote
	bucketID string
	branch   string
	stateKey string
	state    persistedState
}

func OpenRemote(path string, remote Remote, bucketID string) (*Service, error) {
	return OpenRemoteBranch(path, remote, bucketID, "main")
}

// OpenRemoteBranch opens synchronization state for one writable logical
// dataset branch using a transport-neutral capability.
func OpenRemoteBranch(path string, remote Remote, bucketID, branch string) (*Service, error) {
	path = strings.TrimSpace(path)
	bucketID = strings.TrimSpace(bucketID)
	branch, err := normalizeBranch(branch)
	if err != nil {
		return nil, err
	}
	if path == "" || remote == nil || bucketID == "" {
		return nil, fmt.Errorf("Bucket sync path, remote dataset capability, Bucket ID, and branch are required")
	}
	if err := nodeapi.ValidateBinding(bucketID, branch, remote.DatasetBinding()); err != nil {
		return nil, err
	}
	service := &Service{
		path: path, remote: remote, bucketID: bucketID, branch: branch,
		stateKey: workspaceKey(bucketID, branch),
	}
	if err := service.withState(false, func() error { return nil }); err != nil {
		return nil, err
	}
	return service, nil
}

// Pull observes the latest remote head. When pending local stashes exist it
// updates Remote only; their recorded Base is never overwritten.
func (s *Service) Pull(ctx context.Context) (Workspace, error) {
	return s.pull(ctx, true)
}

// Observe records the remote revision without moving the base of a working
// directory. A watcher can encounter a Head before the user accepts its Root.
func (s *Service) Observe(ctx context.Context) (Workspace, error) {
	return s.pull(ctx, false)
}

func (s *Service) pull(ctx context.Context, advance bool) (Workspace, error) {
	if reader, ok := s.remote.(nodeapi.RefReader); ok {
		return s.fetchRefs(ctx, reader, advance, nil)
	}
	head, err := s.remote.ObserveHead(ctx)
	if err != nil {
		return Workspace{}, err
	}
	if head == nil {
		return Workspace{}, fmt.Errorf("remote returned an empty dataset head response")
	}
	if err := nodeapi.ValidateObservedHead(s.bucketID, s.branch, *head); err != nil {
		return Workspace{}, err
	}
	remote, err := headFromRef(*head)
	if err != nil {
		return Workspace{}, err
	}
	var result Workspace
	err = s.withState(true, func() error {
		workspace := s.workspace()
		workspace.Initialized = workspace.Initialized || advance
		remote, err = monotonicHead(workspace.Remote, remote)
		if err != nil {
			return fmt.Errorf("merge observed Bucket head: %w", err)
		}
		workspace.Remote = remote
		workspace.Refs, workspace.RefScope = nil, ""
		if advance && !hasPending(workspace.Stashes) {
			workspace.Base, err = monotonicHead(workspace.Base, remote)
			if err != nil {
				return fmt.Errorf("merge Bucket base: %w", err)
			}
		}
		workspace.UpdatedAt = time.Now().UTC()
		s.state.Workspaces[s.stateKey] = workspace
		result = cloneWorkspace(workspace)
		return nil
	})
	return result, err
}

// AdvanceBase selects exactly the previously observed revision after the
// caller installs it. This does not grant trust or discard pending edits.
func (s *Service) AdvanceBase(base, observed Head) error {
	return s.withState(true, func() error {
		workspace := s.workspace()
		if workspace.Base != base || workspace.Remote != observed || len(workspace.Stashes) != 0 {
			return fmt.Errorf("Bucket workspace changed during synchronization")
		}
		if next, err := monotonicHead(base, observed); err != nil || next != observed {
			return fmt.Errorf("cannot advance to stale Bucket observation")
		}
		workspace.Initialized = true
		workspace.Base = observed
		workspace.UpdatedAt = time.Now().UTC()
		s.state.Workspaces[s.stateKey] = workspace
		return nil
	})
}

// CurrentBase captures the base metadata before a caller starts materializing
// a candidate. The requested root must be the currently recorded base.
func (s *Service) CurrentBase(baseRoot cid.Cid) (Head, error) {
	want := ""
	if baseRoot.Defined() {
		want = baseRoot.String()
	}
	var result Head
	err := s.withState(false, func() error {
		workspace := s.workspace()
		if !workspace.Initialized {
			return ErrNotInitialized
		}
		if workspace.Base.Root != want {
			return fmt.Errorf("candidate base root %q does not match staged workspace base %q", want, workspace.Base.Root)
		}
		result = workspace.Base
		return nil
	})
	return result, err
}

// Stage durably binds a materialized candidate to the base captured before
// its creation. Pull never rewrites this record.
func (s *Service) Stage(candidateRoot cid.Cid, base Head, changeSet cid.Cid, message string) (Stash, error) {
	if !candidateRoot.Defined() {
		return Stash{}, fmt.Errorf("candidate root is undefined")
	}
	if err := validateHead(base); err != nil {
		return Stash{}, fmt.Errorf("candidate base: %w", err)
	}
	var stash Stash
	if err := s.withState(true, func() error {
		workspace := s.workspace()
		if !workspace.Initialized {
			return ErrNotInitialized
		}
		for _, existing := range workspace.Stashes {
			if existing.Status == "pending" && existing.CandidateRoot == candidateRoot.String() {
				if existing.Base != base {
					return fmt.Errorf("candidate is already staged against a different base")
				}
				stash = existing
				return nil
			}
		}
		id, err := randomID()
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		stash = Stash{
			ID: id, PushID: "push_" + id, CandidateRoot: candidateRoot.String(), Base: base,
			Message: strings.TrimSpace(message), Status: "pending", CreatedAt: now, UpdatedAt: now,
		}
		if changeSet.Defined() {
			stash.ChangeSetCID = changeSet.String()
		}
		workspace.Stashes = append(workspace.Stashes, stash)
		workspace.UpdatedAt = now
		s.state.Workspaces[s.stateKey] = workspace
		return nil
	}); err != nil {
		return Stash{}, err
	}
	return stash, nil
}

// RestorePending reinstates an exact frozen stash from a separate durable
// journal. It never generates a new stash or push ID and is intended only for
// crash recovery before retrying Push.
func (s *Service) RestorePending(stash Stash) (Stash, error) {
	if stash.ID == "" || stash.PushID == "" || stash.Status != "pending" || !stash.RequestFrozen {
		return Stash{}, fmt.Errorf("restored Bucket stash identity is incomplete")
	}
	if _, err := cid.Parse(stash.CandidateRoot); err != nil {
		return Stash{}, fmt.Errorf("restored Bucket stash candidate: %w", err)
	}
	if err := validateHead(stash.Base); err != nil {
		return Stash{}, fmt.Errorf("restored Bucket stash base: %w", err)
	}
	if stash.ChangeSetCID != "" {
		if _, err := cid.Parse(stash.ChangeSetCID); err != nil {
			return Stash{}, fmt.Errorf("restored Bucket stash change set: %w", err)
		}
	}
	stash.Message = strings.TrimSpace(stash.Message)
	if stash.CreatedAt.IsZero() {
		return Stash{}, fmt.Errorf("restored Bucket stash creation time is missing")
	}
	if signed := stash.SignedCommit; signed != nil {
		req, err := stash.request(s.branch, "")
		if err != nil {
			return Stash{}, err
		}
		if err := nodeapi.VerifyApplyCommit(s.bucketID, signed.Author, req, *signed); err != nil {
			return Stash{}, fmt.Errorf("invalid frozen commit: %w", err)
		}
	}
	var result Stash
	if err := s.withState(true, func() error {
		workspace := s.workspace()
		if !workspace.Initialized {
			return ErrNotInitialized
		}
		for _, existing := range workspace.Stashes {
			if existing.ID == stash.ID {
				if !sameFrozenStash(existing, stash) {
					return fmt.Errorf("restored Bucket stash conflicts with local stash %s", stash.ID)
				}
				result = existing
				return nil
			}
			if existing.Status == "pending" && existing.CandidateRoot == stash.CandidateRoot {
				return fmt.Errorf("restored Bucket stash candidate already has a different pending identity")
			}
		}
		stash.UpdatedAt = time.Now().UTC()
		if stash.SignedCommit != nil {
			// A hint for local signing only. Publication checks the live account.
			workspace.SigningAuthor = stash.SignedCommit.Author
		}
		workspace.Stashes = append(workspace.Stashes, stash)
		workspace.UpdatedAt = stash.UpdatedAt
		s.state.Workspaces[s.stateKey] = workspace
		result = stash
		return nil
	}); err != nil {
		return Stash{}, err
	}
	return result, nil
}

func sameFrozenStash(existing, restored Stash) bool {
	if existing.SignedCommit != nil || restored.SignedCommit != nil {
		if existing.SignedCommit == nil || restored.SignedCommit == nil || existing.SignedCommit.ID != restored.SignedCommit.ID {
			return false
		}
	}
	return existing.ID == restored.ID &&
		existing.PushID == restored.PushID &&
		existing.CandidateRoot == restored.CandidateRoot &&
		existing.Base == restored.Base &&
		existing.ChangeSetCID == restored.ChangeSetCID &&
		existing.Message == restored.Message &&
		existing.RequestFrozen &&
		existing.Status == "pending"
}

// Push submits a previously staged candidate. It never infers a base from the
// workspace at push time. A failed publication leaves the stash pending for
// a retry with the same push ID. The server compares the frozen base at
// publication time, so a preflight read would add latency without a fence.
func (s *Service) Push(ctx context.Context, candidateRoot cid.Cid, changeSet cid.Cid, message string) (PushOutcome, error) {
	if !candidateRoot.Defined() {
		return PushOutcome{}, fmt.Errorf("candidate root is undefined")
	}
	var stash Stash
	if err := s.withState(true, func() error {
		workspace := s.workspace()
		if !workspace.Initialized {
			return ErrNotInitialized
		}
		found := false
		for i := range workspace.Stashes {
			if workspace.Stashes[i].Status != "pending" || workspace.Stashes[i].CandidateRoot != candidateRoot.String() {
				continue
			}
			found = true
			requestedChangeSet := ""
			if changeSet.Defined() {
				requestedChangeSet = changeSet.String()
			}
			requestedMessage := strings.TrimSpace(message)
			if workspace.Stashes[i].RequestFrozen {
				if requestedChangeSet != "" && requestedChangeSet != workspace.Stashes[i].ChangeSetCID {
					return fmt.Errorf("Bucket retry change set differs from the persisted push request")
				}
				if requestedMessage != "" && requestedMessage != workspace.Stashes[i].Message {
					return fmt.Errorf("Bucket retry message differs from the persisted push request")
				}
			} else {
				if requestedChangeSet != "" {
					workspace.Stashes[i].ChangeSetCID = requestedChangeSet
				}
				if requestedMessage != "" {
					workspace.Stashes[i].Message = requestedMessage
				}
				workspace.Stashes[i].RequestFrozen = true
			}
			workspace.Stashes[i].UpdatedAt = time.Now().UTC()
			stash = workspace.Stashes[i]
			break
		}
		if !found {
			return ErrNotStaged
		}
		workspace.UpdatedAt = time.Now().UTC()
		s.state.Workspaces[s.stateKey] = workspace
		return nil
	}); err != nil {
		return PushOutcome{}, err
	}

	request, err := stash.request(s.branch, "")
	if err != nil {
		return PushOutcome{}, err
	}
	// Persist the envelope before the external effect. If two processes sign
	// concurrently, both send the first signed object committed under the lock.
	if signer, ok := s.remote.(interface {
		PrepareCommit(context.Context, nodeapi.ApplyRequest) (*nodeapi.Commit, error)
	}); ok && request.SignedCommit == nil {
		signed, err := signer.PrepareCommit(ctx, request)
		if err != nil {
			return PushOutcome{}, err
		}
		if signed == nil {
			return PushOutcome{}, fmt.Errorf("empty signed commit")
		}
		if err := nodeapi.VerifyApplyCommit(s.bucketID, signed.Author, request, *signed); err != nil {
			return PushOutcome{}, err
		}
		if err := s.withState(true, func() error {
			w := s.workspace()
			for i := range w.Stashes {
				current := &w.Stashes[i]
				if current.ID != stash.ID || current.PushID != stash.PushID || current.Status != "pending" {
					continue
				}
				if current.SignedCommit == nil {
					current.SignedCommit = signed
				}
				request.SignedCommit = current.SignedCommit
				s.state.Workspaces[s.stateKey] = w
				return nil
			}
			return ErrNotStaged
		}); err != nil {
			return PushOutcome{}, err
		}
	}
	result, err := s.remote.ApplyCandidate(ctx, request)
	if err != nil {
		return PushOutcome{}, err
	}
	if result == nil {
		return PushOutcome{}, fmt.Errorf("remote returned an empty dataset apply response")
	}
	if err := nodeapi.ValidateApplyResult(s.bucketID, request, *result); err != nil {
		return PushOutcome{}, err
	}
	reader, canFetch := s.remote.(nodeapi.RefReader)
	snapshot := result.BucketHead
	usable := canFetch && reader.RefScope() != "" && snapshot.Validate(s.bucketID, 0) == nil && snapshot.Covers(*result)
	var observed bool
	var workspace Workspace
	if err := s.withState(true, func() error {
		current := s.workspace()
		for i := range current.Stashes {
			if current.Stashes[i].ID != stash.ID {
				continue
			}
			if result.Status == "branched" {
				current.Stashes[i].Status = "branched"
				if result.Branch != nil {
					current.Stashes[i].Branch = result.Branch.Name
				}
				current.Stashes[i].Conflicts = conflictsFromRemote(result.Conflicts)
				current.Stashes[i].UpdatedAt = time.Now().UTC()
			} else {
				current.Stashes = append(current.Stashes[:i], current.Stashes[i+1:]...)
			}
			break
		}
		head, err := headFromRef(result.Head)
		if err != nil {
			return err
		}
		current.Remote, err = monotonicHead(current.Remote, head)
		if err != nil {
			return fmt.Errorf("merge pushed Bucket head: %w", err)
		}
		// An observer may have fetched a newer commit. A server merge
		// can also contain files never installed in this working tree.
		if !hasPending(current.Stashes) && result.Status == "fast_forward" && head.Root == stash.CandidateRoot {
			current.Base, err = monotonicHead(current.Base, head)
			if err != nil {
				return fmt.Errorf("merge pushed Bucket base: %w", err)
			}
		}
		if usable {
			// A later observation can win the race against this response.
			// Only reuse a view that also includes this exact publication.
			if next, err := s.mergeRefs(current, reader.RefScope(), snapshot); err == nil && next.Refs.Covers(*result) {
				current, observed = next, true
			}
		}
		current.UpdatedAt = time.Now().UTC()
		s.state.Workspaces[s.stateKey] = current
		workspace = cloneWorkspace(current)
		return nil
	}); err != nil {
		return PushOutcome{}, err
	}
	outcome := PushOutcome{Result: *result, Workspace: workspace}
	outcome.Result.BucketHead = nil // keep one copy in Workspace.Refs
	if observed {
		outcome.Observed = &workspace
	} else if canFetch {
		// Persist the verified receipt before attempting a fallible network read.
		// A read failure cannot turn an acknowledged push into another write.
		next, err := s.fetchRefs(ctx, reader, false, result)
		if err != nil {
			outcome.FetchError = err.Error()
		} else {
			outcome.Workspace = next
			outcome.Observed = &next
		}
	}
	return outcome, nil
}

func (s *Service) Status() (Workspace, error) {
	var result Workspace
	err := s.withState(false, func() error {
		result = cloneWorkspace(s.workspace())
		return nil
	})
	return result, err
}

// ResolveBranched removes one exact conflict stash after the local runtime has
// preserved or explicitly resolved its local candidate. The conflict branch
// remains on the remote executor; this only unlocks the local workspace and
// advances its materialization base to the latest observed target head.
func (s *Service) ResolveBranched(stashID, candidateRoot string, expected Head) (Workspace, error) {
	stashID = strings.TrimSpace(stashID)
	candidateRoot = strings.TrimSpace(candidateRoot)
	if stashID == "" {
		return Workspace{}, fmt.Errorf("branched stash ID is empty")
	}
	if _, err := cid.Parse(candidateRoot); err != nil {
		return Workspace{}, fmt.Errorf("branched stash candidate: %w", err)
	}
	var result Workspace
	err := s.withState(true, func() error {
		workspace := s.workspace()
		if workspace.Remote != expected || len(workspace.Stashes) != 1 {
			return fmt.Errorf("Bucket branch changed during conflict resolution")
		}
		found := false
		for i, stash := range workspace.Stashes {
			if stash.ID != stashID {
				continue
			}
			if stash.Status != "branched" || stash.CandidateRoot != candidateRoot {
				return fmt.Errorf("Bucket stash %s is not the selected branched candidate", stashID)
			}
			workspace.Stashes = append(workspace.Stashes[:i], workspace.Stashes[i+1:]...)
			found = true
			break
		}
		if !found {
			return fmt.Errorf("branched Bucket stash %s was not found", stashID)
		}
		if !hasPending(workspace.Stashes) {
			var err error
			workspace.Base, err = monotonicHead(workspace.Base, workspace.Remote)
			if err != nil {
				return fmt.Errorf("advance resolved Bucket base: %w", err)
			}
		}
		workspace.UpdatedAt = time.Now().UTC()
		s.state.Workspaces[s.stateKey] = workspace
		result = cloneWorkspace(workspace)
		return nil
	})
	return result, err
}

func (s *Service) workspace() Workspace {
	value := s.state.Workspaces[s.stateKey]
	if reader, ok := s.remote.(nodeapi.RefReader); value.Refs != nil && (!ok || reader.RefScope() != value.RefScope) {
		// Never send a cursor obtained from another Gateway, even when its
		// Bucket has the same name. Preserve edit and pending work fences.
		value.Refs, value.RefScope = nil, ""
		if !value.Initialized && len(value.Stashes) == 0 {
			value.Remote = Head{}
		}
	}
	value.BucketID = s.bucketID
	value.Branch = s.branch
	return value
}

func (s *Service) withState(write bool, operation func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	unlock, err := filelock.Acquire(s.path+".lock", 10*time.Second)
	if err != nil {
		return fmt.Errorf("lock Bucket workspace: %w", err)
	}
	defer func() { _ = unlock() }()
	err = s.reload()
	if err != nil {
		return err
	}
	if err := operation(); err != nil {
		return err
	}
	if !write {
		return nil
	}
	return s.write()
}

func (s *Service) reload() error {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.state = persistedState{Version: bucketWorkspaceVersion, Workspaces: map[string]Workspace{}}
		return nil
	}
	if err != nil {
		return err
	}
	if err := securefile.Secure(s.path); err != nil {
		return fmt.Errorf("protect Bucket workspace: %w", err)
	}
	var state persistedState
	if err := strictjson.Decode(data, &state); err != nil {
		return fmt.Errorf("decode Bucket workspace: %w", err)
	}
	if state.Workspaces == nil {
		state.Workspaces = map[string]Workspace{}
	}
	if state.Version != bucketWorkspaceVersion {
		return fmt.Errorf("unsupported Bucket workspace version %d", state.Version)
	}
	if err := validateFreezeFields(data); err != nil {
		return err
	}
	for id, workspace := range state.Workspaces {
		branch, err := normalizeBranch(workspace.Branch)
		if err != nil || workspaceKey(workspace.BucketID, branch) != id {
			return fmt.Errorf("Bucket workspace key does not match record")
		}
		workspace.Branch = branch
		if err := validateHead(workspace.Base); err != nil {
			return fmt.Errorf("Bucket %s base: %w", id, err)
		}
		if err := validateHead(workspace.Remote); err != nil {
			return fmt.Errorf("Bucket %s remote: %w", id, err)
		}
		if workspace.Refs != nil {
			if err := workspace.Refs.Validate(workspace.BucketID, 0); err != nil {
				return fmt.Errorf("Bucket %s refs: %w", id, err)
			}
			if _, err := workspace.Refs.Head(branch); err != nil {
				return fmt.Errorf("Bucket %s refs: %w", id, err)
			}
		}
		for _, stash := range workspace.Stashes {
			if stash.ID == "" || stash.PushID == "" || (stash.Status != "pending" && stash.Status != "branched") {
				return fmt.Errorf("Bucket %s has an invalid stash", id)
			}
			if _, err := cid.Parse(stash.CandidateRoot); err != nil {
				return fmt.Errorf("Bucket %s stash root: %w", id, err)
			}
			if err := validateHead(stash.Base); err != nil {
				return fmt.Errorf("Bucket %s stash base: %w", id, err)
			}
		}
	}
	s.state = state
	return nil
}

func workspaceKey(bucketID, branch string) string {
	return bucketID + "@" + base64.RawURLEncoding.EncodeToString([]byte(branch))
}

func normalizeBranch(raw string) (string, error) {
	return bucketbranch.NormalizeSelector(raw)
}

func validateFreezeFields(data []byte) error {
	var raw struct {
		Workspaces map[string]struct {
			Stashes []json.RawMessage `json:"stashes"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("decode Bucket workspace freeze metadata: %w", err)
	}
	for id, workspace := range raw.Workspaces {
		for i, stash := range workspace.Stashes {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(stash, &fields); err != nil {
				return fmt.Errorf("Bucket %s stash %d freeze metadata: %w", id, i, err)
			}
			encoded, ok := fields["request_frozen"]
			if !ok {
				return fmt.Errorf("Bucket %s stash %d lacks explicit request_frozen", id, i)
			}
			var frozen *bool
			if err := json.Unmarshal(encoded, &frozen); err != nil || frozen == nil {
				return fmt.Errorf("Bucket %s stash %d has invalid request_frozen", id, i)
			}
		}
	}
	return nil
}

func (s *Service) write() error {
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".buckets-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := securefile.Secure(name); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, s.path); err != nil {
		return err
	}
	if err := securefile.Secure(s.path); err != nil {
		return fmt.Errorf("protect Bucket workspace: %w", err)
	}
	// The rename is already committed from the caller's perspective. Directory
	// sync is best-effort because some supported filesystems reject it, and an
	// error after rename would make a successful state transition ambiguous.
	_ = syncParentDirectory(filepath.Dir(s.path))
	return nil
}

func headFromRef(value nodeapi.ObservedHead) (Head, error) {
	head := Head{CommitID: value.CommitID, Root: value.Root, Revision: value.Revision}
	return head, validateHead(head)
}

func validateHead(value Head) error {
	if value.CommitID == "" {
		if value.Root != "" || value.Revision != 0 {
			return fmt.Errorf("empty head has root or revision")
		}
		return nil
	}
	if value.Root == "" || value.Revision == 0 {
		return fmt.Errorf("non-empty head lacks root or revision")
	}
	if _, err := cid.Parse(value.Root); err != nil {
		return err
	}
	return nil
}

func monotonicHead(current, incoming Head) (Head, error) {
	if incoming.Revision < current.Revision {
		return current, nil
	}
	if incoming.Revision > current.Revision {
		return incoming, nil
	}
	if current != incoming {
		return current, fmt.Errorf("revision %d identifies different commits or roots", current.Revision)
	}
	return current, nil
}

func hasPending(values []Stash) bool {
	for _, value := range values {
		if value.Status == "pending" || value.Status == "branched" {
			return true
		}
	}
	return false
}

func conflictsFromRemote(values []nodeapi.Conflict) []Conflict {
	result := make([]Conflict, len(values))
	for i, value := range values {
		result[i] = Conflict{Coordinate: value.Coordinate, Base: value.Base, Local: value.Local, Remote: value.Remote}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Coordinate < result[j].Coordinate })
	return result
}

func cloneWorkspace(value Workspace) Workspace {
	if value.Refs != nil {
		refs := *value.Refs
		refs.Branches = append([]nodeapi.ObservedHead(nil), refs.Branches...)
		value.Refs = &refs
	}
	value.Stashes = append([]Stash(nil), value.Stashes...)
	for i := range value.Stashes {
		if signed := value.Stashes[i].SignedCommit; signed != nil {
			copy := *signed
			copy.Parents = append([]string(nil), signed.Parents...)
			value.Stashes[i].SignedCommit = &copy
		}
		value.Stashes[i].Conflicts = append([]Conflict(nil), value.Stashes[i].Conflicts...)
	}
	return value
}

func randomID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}
