// Package backend defines profile-neutral persistence capabilities. Native
// MALT and compatibility execution ports live under node/profile so blob,
// KV, and ArcTable adapters do not become application-level mega interfaces.
package backend

import (
	"context"
	"errors"
	"fmt"
	"strings"

	cid "github.com/ipfs/go-cid"
)

type scopeContextKey struct{}

// WithScope binds one product-layer execution scope to a request context.
// Scope selection is intentionally outside MALT resolve/read wire profiles.
func WithScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, scopeContextKey{}, strings.TrimSpace(scope))
}

func ScopeFromContext(ctx context.Context) string {
	value, _ := ctx.Value(scopeContextKey{}).(string)
	return strings.TrimSpace(value)
}

// BlobStore owns immutable payload bytes. It is a gateway backend capability,
// not part of the MALT authentication SDK.
type BlobStore interface {
	PutBlob(context.Context, []byte, uint64) (cid.Cid, error)
	GetBlob(context.Context, cid.Cid) ([]byte, error)
	HasBlob(context.Context, cid.Cid) (bool, error)
}

// PhysicalBlobIdentityStore reports the deterministic backend identity used to
// address the same immutable bytes as a caller-visible CID. For example, Kubo
// blockstores are keyed by multihash even when callers use different codecs.
type PhysicalBlobIdentityStore interface {
	PhysicalBlobIdentity(cid.Cid) cid.Cid
}

// PhysicalBlobIdentity returns a backend's canonical byte identity. The bool
// reports whether the backend defines such an identity; cid.Undef with true
// means the implementation violated the same-multihash contract and callers
// must fail closed.
func PhysicalBlobIdentity(store BlobStore, logical cid.Cid) (cid.Cid, bool) {
	identities, ok := store.(PhysicalBlobIdentityStore)
	if !ok || !logical.Defined() {
		return cid.Undef, ok
	}
	physical := identities.PhysicalBlobIdentity(logical)
	if !physical.Defined() || string(physical.Hash()) != string(logical.Hash()) {
		return cid.Undef, true
	}
	return physical, true
}

// Blob is one immutable CAS write request. Codec zero means raw.
type Blob struct {
	Data  []byte
	Codec uint64
}

// BatchBlobStore provides a bounded, backend-native batch path. Embedded
// implementations commit the whole batch atomically; external CAS adapters may
// omit this capability and use the ordered compatibility fallback.
type BatchBlobStore interface {
	PutBlobBatch(context.Context, []Blob) ([]cid.Cid, error)
}

// PutBlobBatch prefers a backend-native batch and otherwise performs ordered
// writes with immediate backpressure. Callers must not infer atomicity from the
// compatibility fallback.
func PutBlobBatch(ctx context.Context, store BlobStore, blocks []Blob) ([]cid.Cid, error) {
	if batch, ok := store.(BatchBlobStore); ok {
		return batch.PutBlobBatch(ctx, blocks)
	}
	results := make([]cid.Cid, 0, len(blocks))
	for _, block := range blocks {
		key, err := store.PutBlob(ctx, block.Data, block.Codec)
		if err != nil {
			return nil, err
		}
		results = append(results, key)
	}
	return results, nil
}

// BoundedBlobStore lets callers enforce a byte ceiling before a backend reads
// an entire object into memory. Implementations should stop reading as soon as
// maxBytes+1 bytes establish that the object is too large.
type BoundedBlobStore interface {
	GetBlobBounded(context.Context, cid.Cid, int64) ([]byte, error)
}

// StorageSnapshot is logical live-state accounting derived from a consistent
// KV iterator. It excludes backend engine amplification and, for external CAS
// backends, excludes payload bytes stored outside the gateway KV.
type StorageSnapshot struct {
	Method             string `json:"method"`
	BlobBackend        string `json:"blob_backend"`
	ExternalCAS        bool   `json:"external_cas"`
	Keys               uint64 `json:"keys"`
	KeyBytes           uint64 `json:"key_bytes"`
	ValueBytes         uint64 `json:"value_bytes"`
	LogicalBytes       uint64 `json:"logical_bytes"`
	CASBlobBytes       uint64 `json:"cas_blob_bytes"`
	CASMetadataBytes   uint64 `json:"cas_metadata_bytes"`
	ScopeMetadataBytes uint64 `json:"scope_metadata_bytes"`
	PublicationBytes   uint64 `json:"publication_bytes"`
	ArcTableBytes      uint64 `json:"arc_table_bytes"`
	UnclassifiedBytes  uint64 `json:"unclassified_bytes"`
}

type StorageInspector interface {
	StorageSnapshot(context.Context) (StorageSnapshot, error)
}

// GetBlobBounded uses a backend's bounded-read capability when available and
// otherwise applies a fail-closed compatibility fallback.
func GetBlobBounded(ctx context.Context, store BlobStore, key cid.Cid, maxBytes int64) ([]byte, error) {
	if bounded, ok := store.(BoundedBlobStore); ok {
		return bounded.GetBlobBounded(ctx, key, maxBytes)
	}
	data, err := store.GetBlob(ctx, key)
	if err != nil {
		return nil, err
	}
	if maxBytes >= 0 && int64(len(data)) > maxBytes {
		return nil, &BlobTooLargeError{Limit: maxBytes, Message: "CAS block exceeds compatibility byte limit"}
	}
	return data, nil
}

// ErrBlobTooLarge identifies a bounded blob read that exceeded the caller's
// byte ceiling. Transport edges decide whether this becomes HTTP 413, an RPC
// status, or another representation.
var ErrBlobTooLarge = errors.New("blob exceeds byte limit")

// BlobTooLargeError carries bounded-read context while remaining compatible
// with errors.Is(err, ErrBlobTooLarge) and errors.As.
type BlobTooLargeError struct {
	Limit   int64
	Message string
}

func (e *BlobTooLargeError) Error() string {
	if e == nil {
		return ErrBlobTooLarge.Error()
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Limit >= 0 {
		return fmt.Sprintf("blob exceeds %d-byte limit", e.Limit)
	}
	return ErrBlobTooLarge.Error()
}

func (e *BlobTooLargeError) Unwrap() error { return ErrBlobTooLarge }

// ErrorCode is a transport-neutral service failure category. HTTP, RPC, and
// other delivery edges map these categories to their own status vocabulary.
type ErrorCode string

const (
	ErrorInvalidArgument ErrorCode = "invalid_argument"
	ErrorNotFound        ErrorCode = "not_found"
	ErrorConflict        ErrorCode = "conflict"
	ErrorGone            ErrorCode = "gone"
	ErrorResourceLimit   ErrorCode = "resource_limit"
	ErrorOutOfRange      ErrorCode = "out_of_range"
	ErrorMalformedData   ErrorCode = "malformed_data"
	ErrorUnavailable     ErrorCode = "unavailable"
)

// ServiceError carries a delivery-independent category and safe client-facing
// message without leaking HTTP concepts into backends or profile execution.
type ServiceError struct {
	Code    ErrorCode
	Message string
}

func (e *ServiceError) Error() string {
	if e == nil || e.Message == "" {
		return "gateway service error"
	}
	return e.Message
}
