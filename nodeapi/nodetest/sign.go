package nodetest

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/nodeapi"
)

// SignedRequest builds repeatable test vectors without a credential store.
// The all-zero seed is for test fixtures only.
func SignedRequest(t testing.TB, dataset, author string, value any) nodeapi.ApplyRequest {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var r nodeapi.ApplyRequest
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	signed, err := nodeapi.SignApply(dataset, author, r, time.UnixMilli(1777000123456), ed25519.NewKeyFromSeed(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// SigningBranch represents a client of an in-process dataset publisher.
type SigningBranch struct {
	nodeapi.DatasetBranch
	Author string
}

func (b SigningBranch) ApplyCandidate(ctx context.Context, req nodeapi.ApplyRequest) (*nodeapi.ApplyResult, error) {
	binding := b.DatasetBinding()
	normalized, err := nodeapi.NormalizeApplyRequest(binding.Branch, req)
	if err != nil {
		return nil, err
	}
	signed, err := nodeapi.SignApply(binding.DatasetID, b.Author, normalized, time.UnixMilli(1777000123456), ed25519.NewKeyFromSeed(make([]byte, 32)))
	if err != nil {
		return nil, err
	}
	return b.DatasetBranch.ApplyCandidate(ctx, signed)
}
