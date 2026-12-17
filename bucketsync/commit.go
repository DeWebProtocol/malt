package bucketsync

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/dewebprotocol/malt-client/nodeapi"
)

type localSigner interface {
	SigningAuthor(context.Context) (string, error)
	PrepareLocalCommit(context.Context, nodeapi.ApplyRequest, string) (*nodeapi.Commit, error)
}

// SignStash preserves both the parent and signed envelope across restarts.
// The author is a hint for offline signing, never an authorization decision.
// Publication requires a live identity check even on retry. A network outage
// can return a durably signed stash alongside an error that blocks upload.
func (s *Service) SignStash(ctx context.Context, stash Stash, localOnly bool) (Stash, error) {
	signer, ok := s.remote.(localSigner)
	if !ok {
		return Stash{}, fmt.Errorf("Bucket transport cannot sign local commits")
	}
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
	stash = *current
	req, err := nodeapi.NormalizeApplyRequest(s.branch, nodeapi.ApplyRequest{
		OperationID: stash.PushID, Branch: s.branch, BaseCommit: stash.Base.CommitID, BaseRoot: stash.Base.Root, BaseRevision: stash.Base.Revision,
		CandidateRoot: stash.CandidateRoot, ChangeSetCID: stash.ChangeSetCID, Message: stash.Message,
	})
	if err != nil {
		return Stash{}, err
	}
	signed := stash.SignedCommit
	author := refs.SigningAuthor
	if signed != nil {
		author = signed.Author
	}
	var offline error
	refreshed := false
	if !localOnly || author == "" {
		live, lookupErr := signer.SigningAuthor(ctx)
		if lookupErr != nil {
			var network net.Error
			if ctx.Err() != nil || author == "" || !errors.As(lookupErr, &network) {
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
			refreshed = true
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
		if refreshed {
			w.SigningAuthor = author
		}
		stash = *cur
		s.state.Workspaces[s.stateKey] = w
		return nil
	})
	if err != nil {
		return Stash{}, err
	}
	if offline != nil {
		return stash, fmt.Errorf("local commit %s saved; cannot confirm signing identity for publication: %w", signed.ID, offline)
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
