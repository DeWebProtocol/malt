package transport

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/protocol"
	cid "github.com/ipfs/go-cid"
)

// Authenticate returns typed, untrusted binding/traversal/range evidence.
// Application code must verify with Core against its caller-selected request.
func (c *Client) Authenticate(ctx context.Context, q protocol.AuthenticationRequest) (*protocol.AuthenticationResult, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	request, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	raw, err := c.postProfile(ctx, "/v1/authentication/query", request, protocol.ProofListMediaType)
	if err != nil {
		return nil, err
	}
	result, err := protocol.DecodeProofList(q, raw)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) MaterializeAuthentication(ctx context.Context, candidate protocol.AuthenticationCandidate) (cid.Cid, error) {
	op, err := c.outgoingUpdate(ctx, candidate, nil)
	if err != nil {
		return cid.Undef, err
	}
	root, err := c.sendUpdate(ctx, op)
	if err == nil {
		c.before.remember(op.Root, candidate.State)
	}
	return root, err
}

func (c *Client) MaterializeAuthenticationBatch(ctx context.Context, batch protocol.AuthenticationBatch) (protocol.AuthenticationReceipt, error) {
	digest, err := batch.Digest()
	if err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	out := updateBatch{Base: batch.Base, Root: batch.Root, Delta: batchChanges{TransactionID: batch.TransactionID, Digest: digest}}
	staged := make(map[string]engine.State, len(batch.Candidates))
	for _, candidate := range batch.Candidates {
		op, err := c.outgoingUpdate(ctx, candidate, staged)
		if err != nil {
			return protocol.AuthenticationReceipt{}, err
		}
		staged[op.Root] = candidate.State
		out.Delta.Updates = append(out.Delta.Updates, op)
	}
	var raw json.RawMessage
	if err := c.doNative(ctx, http.MethodPost, "/v1/authentication/update-batches", nil, out, &raw); err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	receipt, err := protocol.DecodeAuthenticationReceipt(raw)
	if err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	if err := receipt.Validate(batch); err != nil {
		return protocol.AuthenticationReceipt{}, err
	}
	for root, state := range staged {
		c.before.remember(root, state)
	}
	return receipt, nil
}
