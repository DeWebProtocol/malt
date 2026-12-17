// Package node adapts shared storage and authentication services to the
// public Node API. Services take no HTTP request/response objects and do not
// own network routing, daemon control, or client trust.
package node

import (
	"context"
	"errors"
	"fmt"

	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-client/nodeapi"
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

// CAS retains the backend's scope, lifecycle, authorization, and quota policy
// while enforcing the same immutable-byte contract used by local/RPC clients.
type CAS struct{ store backend.BlobStore }

func NewCAS(store backend.BlobStore) *CAS { return &CAS{store: store} }

func (s *CAS) ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || s.store == nil {
		return fmt.Errorf("node CAS backend is unavailable")
	}
	return nil
}

func (s *CAS) Put(ctx context.Context, data []byte) (cid.Cid, error) {
	return s.PutWithCodec(ctx, data, cid.Raw)
}

func (s *CAS) PutWithCodec(ctx context.Context, data []byte, codec uint64) (cid.Cid, error) {
	if err := s.ready(ctx); err != nil {
		return cid.Undef, err
	}
	if codec == 0 {
		codec = cid.Raw
	}
	want, err := blockCID(data, codec)
	if err != nil {
		return cid.Undef, err
	}
	got, err := s.store.PutBlob(ctx, data, codec)
	if err != nil {
		return cid.Undef, err
	}
	if !got.Equals(want) {
		return cid.Undef, fmt.Errorf("%w: node CAS writer returned a different CID", nodeapi.ErrCorruptedBlock)
	}
	return got, nil
}

func (s *CAS) Get(ctx context.Context, key cid.Cid) ([]byte, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	if !key.Defined() {
		return nil, fmt.Errorf("%w: undefined CID", nodeapi.ErrCorruptedBlock)
	}
	data, err := s.store.GetBlob(ctx, key)
	if err != nil {
		var serviceErr *backend.ServiceError
		if errors.As(err, &serviceErr) && serviceErr.Code == backend.ErrorNotFound {
			return nil, errors.Join(nodeapi.ErrNotFound, err)
		}
		return nil, err
	}
	actual, err := key.Prefix().Sum(data)
	if err != nil || !actual.Equals(key) {
		return nil, fmt.Errorf("%w: node CAS bytes differ from selected CID", nodeapi.ErrCorruptedBlock)
	}
	return append([]byte(nil), data...), nil
}

func (s *CAS) Has(ctx context.Context, key cid.Cid) (bool, error) {
	if err := s.ready(ctx); err != nil {
		return false, err
	}
	if !key.Defined() {
		return false, fmt.Errorf("%w: undefined CID", nodeapi.ErrCorruptedBlock)
	}
	return s.store.HasBlob(ctx, key)
}

func (s *CAS) PutBatch(ctx context.Context, blocks []nodeapi.Block) ([]nodeapi.PutResult, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	if len(blocks) == 0 {
		return []nodeapi.PutResult{}, nil
	}
	values := make([]backend.Blob, len(blocks))
	want := make([]cid.Cid, len(blocks))
	for i, block := range blocks {
		codec := block.Codec
		if codec == 0 {
			codec = cid.Raw
		}
		key, err := blockCID(block.Data, codec)
		if err != nil {
			return nil, err
		}
		values[i] = backend.Blob{Data: block.Data, Codec: codec}
		want[i] = key
	}
	keys, err := backend.PutBlobBatch(ctx, s.store, values)
	if err != nil {
		return nil, err
	}
	if len(keys) != len(blocks) {
		return nil, fmt.Errorf("%w: node CAS batch result count differs", nodeapi.ErrCorruptedBlock)
	}
	results := make([]nodeapi.PutResult, len(keys))
	for i, key := range keys {
		if !key.Equals(want[i]) {
			return nil, fmt.Errorf("%w: node CAS batch result %d changed CID", nodeapi.ErrCorruptedBlock, i)
		}
		results[i] = nodeapi.PutResult{CID: key, Status: nodeapi.PutStatusStored}
	}
	return results, nil
}

func (s *CAS) HasBatch(ctx context.Context, keys []cid.Cid) ([]bool, error) {
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	for _, key := range keys {
		if !key.Defined() {
			return nil, fmt.Errorf("%w: undefined batch CID", nodeapi.ErrCorruptedBlock)
		}
	}
	results := make([]bool, len(keys))
	for i, key := range keys {
		present, err := s.Has(ctx, key)
		if err != nil {
			return nil, err
		}
		results[i] = present
	}
	return results, nil
}

func blockCID(data []byte, codec uint64) (cid.Cid, error) {
	return (cid.Prefix{Version: 1, Codec: codec, MhType: mh.SHA2_256, MhLength: -1}).Sum(data)
}

var _ nodeapi.BatchCAS = (*CAS)(nil)
