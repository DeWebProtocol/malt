package bucketsync

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/dewebprotocol/malt-client/nodeapi"
	cid "github.com/ipfs/go-cid"
)

type localSigner interface {
	SigningAuthor(context.Context) (string, error)
	PrepareLocalCommit(context.Context, nodeapi.ApplyRequest, string) (*nodeapi.Commit, error)
}

// CommitOptions governs a new signature only. A retry always uses the
// original envelope, even if the workspace policy has since changed.
type CommitOptions struct {
	LocalOnly     bool
	FreezeOffline bool
	MergePolicy   string
}

// PrepareCommit returns a signed, detached stash. The caller first persists
// it together with the snapshot index, then registers it via RestorePending.
// A signing failure cannot leave an unsigned request in the retry queue.
// With FreezeOffline, a signed result accompanied by a network error may
// be saved locally. Its author must be checked again before publication.
func (s *Service) PrepareCommit(ctx context.Context, candidate cid.Cid, base Head, message string, opts CommitOptions) (Stash, error) {
	if !candidate.Defined() {
		return Stash{}, fmt.Errorf("candidate root is undefined")
	}
	refs, err := s.Status()
	if err != nil {
		return Stash{}, err
	}
	if !refs.Initialized {
		return Stash{}, ErrNotInitialized
	}
	if refs.Base != base || len(refs.Stashes) != 0 {
		return Stash{}, fmt.Errorf("workspace changed before signing")
	}
	id, err := randomID()
	if err != nil {
		return Stash{}, err
	}
	now := time.Now().UTC()
	stash := Stash{
		ID: id, PushID: "push_" + id, CandidateRoot: candidate.String(), Base: base,
		Message: strings.TrimSpace(message), Status: "pending", CreatedAt: now, UpdatedAt: now,
	}
	return s.sign(ctx, stash, refs.SigningAuthor, opts)
}

func (stash Stash) request(branch, mergePolicy string) (nodeapi.ApplyRequest, error) {
	if stash.SignedCommit != nil {
		mergePolicy = stash.SignedCommit.MergePolicy
	}
	return nodeapi.NormalizeApplyRequest(branch, nodeapi.ApplyRequest{
		OperationID: stash.PushID, Branch: branch, BaseCommit: stash.Base.CommitID, BaseRoot: stash.Base.Root, BaseRevision: stash.Base.Revision,
		CandidateRoot: stash.CandidateRoot, ChangeSetCID: stash.ChangeSetCID, Message: stash.Message,
		MergePolicy: mergePolicy, SignedCommit: stash.SignedCommit,
	})
}

// SignStash preserves both the parent and signed envelope across restarts.
// The author is a hint for offline signing, never an authorization decision.
// Publication requires a live identity check even on retry. A network outage
// can return a durably signed stash alongside an error that blocks upload.
func (s *Service) SignStash(ctx context.Context, stash Stash, localOnly bool) (Stash, error) {
	refs, err := s.Status()
	if err != nil {
		return Stash{}, err
	}
	// A retry may still hold the unsigned value returned by Stage before a
	// different call successfully froze the signature. Use the durable copy.
	current, err := pendingForSignature(refs, stash)
	if err != nil {
		return Stash{}, err
	}
	signedStash, signErr := s.sign(ctx, *current, refs.SigningAuthor, CommitOptions{LocalOnly: localOnly, FreezeOffline: true})
	signed := signedStash.SignedCommit
	if signed == nil {
		return Stash{}, signErr
	}
	err = s.withState(true, func() error {
		w := s.workspace()
		cur, err := pendingForSignature(w, stash)
		if err != nil {
			return err
		}
		if cur.SignedCommit != nil && cur.SignedCommit.ID != signed.ID {
			return fmt.Errorf("signed commit changed during staging")
		}
		cur.SignedCommit = signed
		cur.RequestFrozen = true
		if signErr == nil && (!localOnly || refs.SigningAuthor == "") {
			w.SigningAuthor = signed.Author
		}
		stash = *cur
		s.state.Workspaces[s.stateKey] = w
		return nil
	})
	if err != nil {
		return Stash{}, err
	}
	if signErr != nil {
		return stash, fmt.Errorf("local commit %s saved: %w", signed.ID, signErr)
	}
	return stash, nil
}

func (s *Service) sign(ctx context.Context, stash Stash, author string, opts CommitOptions) (Stash, error) {
	signer, ok := s.remote.(localSigner)
	if !ok {
		return Stash{}, fmt.Errorf("Bucket transport cannot sign local commits")
	}
	req, err := stash.request(s.branch, opts.MergePolicy)
	if err != nil {
		return Stash{}, err
	}
	signed := stash.SignedCommit
	if signed != nil {
		author = signed.Author
	}
	var offline error
	if !opts.LocalOnly || author == "" {
		live, lookupErr := signer.SigningAuthor(ctx)
		if lookupErr != nil {
			var network net.Error
			if !opts.FreezeOffline || ctx.Err() != nil || author == "" || !errors.As(lookupErr, &network) {
				return Stash{}, fmt.Errorf("verify workspace signing identity: %w", lookupErr)
			}
			offline = lookupErr
		} else {
			if strings.TrimSpace(live) == "" {
				return Stash{}, fmt.Errorf("empty workspace signing identity")
			}
			if signed != nil && signed.Author != live {
				return Stash{}, fmt.Errorf("pending commit %s belongs to %q; sign in as that author before publishing", signed.ID, signed.Author)
			}
			author = live
		}
	}
	if signed == nil {
		signed, err = signer.PrepareLocalCommit(ctx, req, author)
		if err != nil {
			return Stash{}, err
		}
	}
	if signed == nil {
		return Stash{}, fmt.Errorf("local signer returned no commit")
	}
	if err := nodeapi.VerifyApplyCommit(s.bucketID, author, req, *signed); err != nil {
		return Stash{}, err
	}
	stash.SignedCommit, stash.RequestFrozen = signed, true
	if offline != nil {
		return stash, fmt.Errorf("cannot confirm signing identity for publication: %w", offline)
	}
	return stash, nil
}

func pendingForSignature(refs Workspace, requested Stash) (*Stash, error) {
	for i := range refs.Stashes {
		current := &refs.Stashes[i]
		if current.ID == requested.ID && current.PushID == requested.PushID && current.Status == "pending" &&
			current.Base == requested.Base && current.CandidateRoot == requested.CandidateRoot &&
			current.Message == requested.Message && current.ChangeSetCID == requested.ChangeSetCID &&
			(requested.SignedCommit == nil || current.SignedCommit != nil && current.SignedCommit.ID == requested.SignedCommit.ID) {
			return current, nil
		}
	}
	return nil, ErrNotStaged
}
