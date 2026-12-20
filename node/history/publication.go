package history

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/dewebprotocol/malt-client/internal/bucketbranch"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
)

// CreateBranch adds a new writable ref. If fromCommit is empty the branch
// starts empty, otherwise it points to the existing immutable signed commit.
func (s *Store) CreateBranch(ctx context.Context, name, fromCommit string) (nodeapi.ObservedHead, error) {
	selector, err := bucketbranch.NormalizeExplicit(name)
	if err != nil {
		return nodeapi.ObservedHead{}, ErrInvalid
	}
	name, err = bucketbranch.RefName(selector)
	if err != nil {
		return nodeapi.ObservedHead{}, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := refPrefix + name
	exists, err := s.kv.Has(ctx, []byte(key))
	if err != nil {
		return nodeapi.ObservedHead{}, err
	}
	if exists {
		return nodeapi.ObservedHead{}, ErrConflict
	}
	ref := s.newRef(name, "explicit")
	if fromCommit != "" {
		commit, err := s.GetCommit(ctx, fromCommit)
		if err != nil {
			return nodeapi.ObservedHead{}, err
		}
		if err := s.prepare(ctx, commit); err != nil {
			return nodeapi.ObservedHead{}, err
		}
		ref.CommitID, ref.Root, ref.Revision = commit.ID, commit.Root, 1
	}
	batch := s.kv.Batch()
	defer batch.Cancel()
	if err := s.stageRef(ctx, batch, ref); err != nil {
		return nodeapi.ObservedHead{}, err
	}
	if err := batch.Commit(ctx); err != nil {
		return nodeapi.ObservedHead{}, err
	}
	s.notifyChange()
	return ref, s.install(ctx, ref)
}

func (s *Store) prepare(ctx context.Context, commit nodeapi.Commit) error {
	root, err := cid.Parse(commit.Root)
	if err != nil {
		return ErrInvalid
	}
	if desc, _, err := maltcid.ParseRoot(root); err != nil || desc.Layout != maltcid.Map {
		return fmt.Errorf("%w: expected a Map Root", ErrInvalid)
	}
	if commit.ChangeSetCID != "" {
		changeSet, err := cid.Parse(commit.ChangeSetCID)
		if err != nil {
			return ErrInvalid
		}
		found, err := s.roots.HasBlob(ctx, changeSet)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: change set", ErrNotFound)
		}
	}
	return s.roots.PreparePublication(ctx, root)
}

func (s *Store) conflictName(commitID string) string {
	return "conflicts/" + s.id.Owner + "/" + commitID
}

// Push atomically publishes one signed candidate. A concurrent edit based on
// a different known version is preserved in a separate, non-writable ref.
func (s *Store) Push(ctx context.Context, request nodeapi.ApplyRequest) (nodeapi.ApplyResult, error) {
	var zero nodeapi.ApplyResult
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	req, err := nodeapi.NormalizeApplyRequest(request.Branch, request)
	if err != nil || req.SignedCommit == nil {
		return zero, ErrInvalid
	}
	commit := *req.SignedCommit
	if err := nodeapi.VerifyApplyCommit(s.id.Bucket, s.id.Owner, req, commit); err != nil {
		return zero, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pushKey := pushPrefix + base64.RawURLEncoding.EncodeToString([]byte(req.OperationID))
	var result nodeapi.ApplyResult
	err = s.read(ctx, pushKey, &result)
	if err == nil {
		// The signed receipt binds the canonical intent and device key. A
		// retried signature can have a new timestamp without a second write.
		if err := nodeapi.ValidateApplyResult(s.id.Bucket, req, result); err != nil {
			return zero, ErrConflict
		}
		if err := kvstore.ConfirmDurable(ctx, s.kv); err != nil {
			return zero, err
		}
		// Never roll back an advanced branch to an old receipt.
		ref := result.Head
		if result.Branch != nil {
			ref = *result.Branch
		}
		current, err := s.getRef(ctx, ref.Name)
		if err != nil {
			return zero, err
		}
		return result, s.install(ctx, current)
	}
	if !errors.Is(err, ErrNotFound) {
		return zero, err
	}
	head, err := s.Head(ctx, req.Branch)
	if err != nil {
		return zero, err
	}
	ref := head
	result = nodeapi.ApplyResult{Candidate: commit, Commit: commit, Head: head}
	if head.CommitID == req.BaseCommit && head.Root == req.BaseRoot && head.Revision == req.BaseRevision {
		if ref.Revision == math.MaxUint64 {
			return zero, ErrConflict
		}
		ref.Revision++
		ref.CommitID, ref.Root, ref.UpdatedAt = commit.ID, commit.Root, time.Now().UTC()
		result.Status, result.Head = "fast_forward", ref
	} else {
		// Do not orphan a parent or accept a false binding for an existing
		// commit. A competing first edit on an empty base has no parent.
		if req.BaseCommit != "" {
			parent, err := s.GetCommit(ctx, req.BaseCommit)
			if err != nil {
				return zero, err
			}
			if parent.Root != req.BaseRoot {
				return zero, ErrConflict
			}
		}
		ref = s.newRef(s.conflictName(commit.ID), "conflict")
		ref.CommitID, ref.Root, ref.Revision = commit.ID, commit.Root, 1
		result.Status, result.Branch, result.MergeBase = "branched", &ref, req.BaseRoot
		result.Conflicts = []nodeapi.Conflict{{Coordinate: "@history"}}
	}
	if err := nodeapi.ValidateApplyResult(s.id.Bucket, req, result); err != nil {
		return zero, err
	}
	if err := s.prepare(ctx, commit); err != nil {
		return zero, err
	}
	batch := s.kv.Batch()
	defer batch.Cancel()
	if err := put(batch, commitPrefix+commit.ID, commit); err != nil {
		return zero, err
	}
	if err := s.stageRef(ctx, batch, ref); err != nil {
		return zero, err
	}
	if err := put(batch, pushKey, result); err != nil {
		return zero, err
	}
	if err := batch.Commit(ctx); err != nil {
		return zero, err
	}
	s.notifyChange()
	return result, s.install(ctx, ref)
}

type branch struct {
	store   *Store
	binding nodeapi.DatasetBinding
}

// Branch binds the same publication rules to an in-process client. It does
// not supply a signing key or authorize a remote caller.
func (s *Store) Branch(selector string) (nodeapi.DatasetBranch, error) {
	name, err := nodeapi.NormalizeBranch(selector)
	if err != nil {
		return nil, ErrInvalid
	}
	return &branch{s, nodeapi.DatasetBinding{DatasetID: s.id.Bucket, Branch: name}}, nil
}

func (b *branch) DatasetBinding() nodeapi.DatasetBinding { return b.binding }

func (b *branch) RefScope() string { return "node-" + b.store.id.MergeKey }

func (b *branch) FetchRefs(ctx context.Context, since uint64) (*nodeapi.RefSnapshot, error) {
	return b.store.FetchRefs(ctx, since)
}

func (b *branch) ObserveHead(ctx context.Context) (*nodeapi.ObservedHead, error) {
	head, err := b.store.Head(ctx, b.binding.Branch)
	if err != nil {
		return nil, err
	}
	return &head, nil
}

func (b *branch) ApplyCandidate(ctx context.Context, request nodeapi.ApplyRequest) (*nodeapi.ApplyResult, error) {
	req, err := nodeapi.NormalizeApplyRequest(b.binding.Branch, request)
	if err != nil {
		return nil, ErrInvalid
	}
	result, err := b.store.Push(ctx, req)
	if err != nil {
		return nil, err
	}
	result.BucketHead, _ = b.store.FetchRefs(ctx, 0)
	return &result, nil
}
