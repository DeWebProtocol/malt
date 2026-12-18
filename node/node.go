package node

import (
	"context"
	"errors"

	"github.com/dewebprotocol/malt-client/node/history"
	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/native"
	"github.com/dewebprotocol/malt-core/auth/commitment/ipa"
	"github.com/dewebprotocol/malt-core/auth/commitment/kzg"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	cid "github.com/ipfs/go-cid"
)

// Config binds an owner-local Bucket to one exclusively held KV namespace.
// A nil Blobs selects embedded CAS. Components are borrowed: callers must
// keep them open until all operations stop, then close their own stores.
type Config struct {
	KV         kvstore.KVStore
	Blobs      backend.BlobStore
	BucketID   string
	Layout     string
	Encryption string
}

// Node is the in-process single-owner composition. It never opens a network
// listener or reads a client trust store. A managed host can instead compose
// Authentication and NewCAS with its own scoped, authorized stores.
type Node struct {
	Authentication
	CAS                        *CAS
	History                    *history.Store
	bucket, layout, encryption string
}

func (n *Node) BucketID() string   { return n.bucket }
func (n *Node) Layout() string     { return n.layout }
func (n *Node) Encryption() string { return n.encryption }

// MaterializeAuthentication requires the same payload availability for single
// updates as for batches. Other hosts can supply their own admission policy.
func (n *Node) MaterializeAuthentication(ctx context.Context, c protocol.AuthenticationCandidate) (cid.Cid, error) {
	if err := embedded.ValidateCandidateDependencies(ctx, c, n.Payloads, n.Native); err != nil {
		return cid.Undef, err
	}
	return n.Authentication.MaterializeAuthentication(ctx, c)
}

type publication struct {
	*embedded.Service
	blobs backend.BlobStore
}

func (p publication) PutBlob(ctx context.Context, data []byte, codec uint64) (cid.Cid, error) {
	return p.blobs.PutBlob(ctx, data, codec)
}
func (p publication) PutBlobBatch(ctx context.Context, blocks []backend.Blob) ([]cid.Cid, error) {
	return backend.PutBlobBatch(ctx, p.blobs, blocks)
}
func (p publication) GetBlob(ctx context.Context, key cid.Cid) ([]byte, error) {
	if data, ok := backend.InlineBlobPayload(key); ok {
		return data, nil
	}
	return p.blobs.GetBlob(ctx, key)
}

func (p publication) HasBlob(ctx context.Context, key cid.Cid) (bool, error) {
	if _, ok := backend.InlineBlobPayload(key); ok {
		return true, nil
	}
	return p.blobs.HasBlob(ctx, key)
}

func Open(ctx context.Context, cfg Config) (*Node, error) {
	if cfg.Layout == "" {
		cfg.Layout = "flat-v1"
	}
	if cfg.KV == nil || cfg.BucketID == "" || (cfg.Layout != "flat-v1" && cfg.Layout != "rooted-v1") {
		return nil, errors.New("a store, Bucket ID and supported layout are required")
	}
	if cfg.Encryption != "" && (cfg.Encryption != "e2ee" || cfg.Layout != "flat-v1") {
		return nil, errors.New("Bucket encryption must be omitted or e2ee with flat-v1")
	}
	k, err := kzg.NewScheme()
	if err != nil {
		return nil, err
	}
	i, err := ipa.NewCommitterScheme(ipa.ProfileCompact)
	if err != nil {
		return nil, err
	}
	native, err := embedded.Open(ctx, cfg.BucketID, cfg.KV, embedded.WithStoreOwnership(false),
		embedded.WithCommitmentBackend(maltcid.BackendKindKZG, k),
		embedded.WithCommitmentBackend(maltcid.BackendKindIPA, i))
	if err != nil {
		return nil, err
	}
	blobs := cfg.Blobs
	if blobs == nil {
		blobs = native
	}
	local := publication{native, blobs}
	refs, err := history.Open(ctx, cfg.KV, local, cfg.BucketID, "self", cfg.Layout, cfg.Encryption)
	if err != nil {
		return nil, err
	}
	return &Node{Authentication: Authentication{Native: native, Payloads: local}, CAS: NewCAS(local), History: refs, bucket: cfg.BucketID, layout: cfg.Layout, encryption: cfg.Encryption}, nil
}
