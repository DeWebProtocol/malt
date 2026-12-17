package node

import (
	"context"

	maltprofile "github.com/dewebprotocol/malt-client/node/profile"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-core/protocol"
	cid "github.com/ipfs/go-cid"
)

// NativeStore is the per-scope persistence capability used by the node.
type NativeStore interface {
	maltprofile.UpdatePlanner
	nodeapi.AuthenticationSnapshot
	ValidateMaterializedRoots(context.Context, []cid.Cid) error
	Authenticate(context.Context, protocol.AuthenticationRequest) (protocol.AuthenticationResult, error)
	AuthenticationCandidate(context.Context, cid.Cid) (protocol.AuthenticationCandidate, error)
	MaterializeAuthentication(context.Context, protocol.AuthenticationCandidate) (string, error)
	MaterializeAuthenticationBatchWithPayloads(context.Context, protocol.AuthenticationBatch, backend.BlobStore) (protocol.AuthenticationReceipt, error)
}

// Authentication exposes one native store through the shared Node API.
// Payloads is the caller-authorized store for this scope. It can differ from
// the embedded CAS, for example when a host delegates immutable storage.
type Authentication struct {
	Native   NativeStore
	Payloads backend.BlobStore
}

var (
	_ nodeapi.Authentication       = Authentication{}
	_ nodeapi.AuthenticationWriter = Authentication{}
	_ nodeapi.AuthenticationBatch  = Authentication{}
)

func (s Authentication) Authenticate(ctx context.Context, q protocol.AuthenticationRequest) (*protocol.AuthenticationResult, error) {
	if err := q.Validate(); err != nil {
		return nil, &backend.ServiceError{Code: backend.ErrorInvalidArgument, Message: err.Error()}
	}
	result, err := s.Native.Authenticate(ctx, q)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func (s Authentication) AuthenticationCandidate(ctx context.Context, root cid.Cid) (*protocol.AuthenticationCandidate, error) {
	result, err := s.Native.AuthenticationCandidate(ctx, root)
	if err != nil {
		return nil, err
	}
	if err := nodeapi.ValidateCandidateResult(root, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (s Authentication) MaterializeAuthentication(ctx context.Context, candidate protocol.AuthenticationCandidate) (cid.Cid, error) {
	expected, err := nodeapi.CandidateRoot(candidate)
	if err != nil {
		return cid.Undef, &backend.ServiceError{Code: backend.ErrorInvalidArgument, Message: err.Error()}
	}
	raw, err := s.Native.MaterializeAuthentication(ctx, candidate)
	if err != nil {
		return cid.Undef, err
	}
	root, err := cid.Parse(raw)
	if err != nil {
		return cid.Undef, err
	}
	if err := nodeapi.ValidateMaterializedRoot(expected, root); err != nil {
		return cid.Undef, err
	}
	return root, nil
}

func (s Authentication) MaterializeAuthenticationBatch(ctx context.Context, batch protocol.AuthenticationBatch) (protocol.AuthenticationReceipt, error) {
	if err := batch.Validate(); err != nil {
		return protocol.AuthenticationReceipt{}, &backend.ServiceError{Code: backend.ErrorInvalidArgument, Message: err.Error()}
	}
	receipt, err := s.Native.MaterializeAuthenticationBatchWithPayloads(ctx, batch, s.Payloads)
	if err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	if err := receipt.Validate(batch); err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	return receipt, nil
}
