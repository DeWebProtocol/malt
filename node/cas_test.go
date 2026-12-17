package node

import (
	"context"
	"errors"
	"testing"

	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-client/nodeapi"
	cid "github.com/ipfs/go-cid"
)

type dishonestCAS struct {
	body  []byte
	keys  []cid.Cid
	err   error
	calls int
}

func (s *dishonestCAS) PutBlob(context.Context, []byte, uint64) (cid.Cid, error) {
	s.calls++
	return cid.MustParse("bafkqaaa"), s.err
}
func (s *dishonestCAS) PutBlobBatch(context.Context, []backend.Blob) ([]cid.Cid, error) {
	s.calls++
	return s.keys, s.err
}
func (s *dishonestCAS) GetBlob(context.Context, cid.Cid) ([]byte, error) {
	s.calls++
	return s.body, s.err
}
func (s *dishonestCAS) HasBlob(context.Context, cid.Cid) (bool, error) {
	s.calls++
	return false, s.err
}

func TestCASRejectsCorruptBackendResults(t *testing.T) {
	store := &dishonestCAS{body: []byte("wrong bytes")}
	s := NewCAS(store)
	key, err := blockCID([]byte("expected bytes"), cid.Raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(t.Context(), key); !errors.Is(err, nodeapi.ErrCorruptedBlock) {
		t.Fatalf("Get: %v", err)
	}
	if _, err := s.Put(t.Context(), []byte("expected bytes")); !errors.Is(err, nodeapi.ErrCorruptedBlock) {
		t.Fatalf("Put: %v", err)
	}
	blocks := []nodeapi.Block{{Data: []byte("expected bytes")}}
	for _, keys := range [][]cid.Cid{nil, {cid.MustParse("bafkqaaa")}, {key, key}} {
		store.keys = keys
		if result, err := s.PutBatch(t.Context(), blocks); !errors.Is(err, nodeapi.ErrCorruptedBlock) || result != nil {
			t.Fatalf("PutBatch: %#v, %v", result, err)
		}
	}
}

func TestCASPreservesNotFoundAndPreflightsCancellation(t *testing.T) {
	missing := &backend.ServiceError{Code: backend.ErrorNotFound, Message: "missing block"}
	store := &dishonestCAS{err: missing}
	s := NewCAS(store)
	if _, err := s.Get(t.Context(), cid.MustParse("bafkqaaa")); !errors.Is(err, nodeapi.ErrNotFound) || !errors.Is(err, missing) {
		t.Fatalf("Get: %v", err)
	}
	store.calls = 0
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.PutBatch(ctx, []nodeapi.Block{{Data: []byte("unwritten")}}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.HasBatch(t.Context(), []cid.Cid{cid.MustParse("bafkqaaa"), cid.Undef}); !errors.Is(err, nodeapi.ErrCorruptedBlock) {
		t.Fatal(err)
	}
	if store.calls != 0 {
		t.Fatalf("invalid requests reached backend %d times", store.calls)
	}
}
