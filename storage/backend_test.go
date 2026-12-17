package backend

import (
	"context"
	"errors"
	"testing"

	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

func TestGetBlobBoundedReturnsDomainLimitError(t *testing.T) {
	store := staticBlobStore{data: []byte("oversized")}
	_, err := GetBlobBounded(t.Context(), store, cid.MustParse("bafkqaaa"), 4)
	var tooLarge *BlobTooLargeError
	if !errors.Is(err, ErrBlobTooLarge) || !errors.As(err, &tooLarge) || tooLarge.Limit != 4 {
		t.Fatalf("GetBlobBounded() error = %#v", err)
	}
	var serviceErr *ServiceError
	if errors.As(err, &serviceErr) {
		t.Fatalf("bounded backend read returned unrelated service error: %#v", serviceErr)
	}
}

type staticBlobStore struct{ data []byte }

func (s staticBlobStore) PutBlob(context.Context, []byte, uint64) (cid.Cid, error) {
	return cid.Undef, errors.New("unsupported")
}
func (s staticBlobStore) GetBlob(context.Context, cid.Cid) ([]byte, error) {
	return append([]byte(nil), s.data...), nil
}
func (staticBlobStore) HasBlob(context.Context, cid.Cid) (bool, error) { return true, nil }

type identityBlobStore struct {
	staticBlobStore
	physical cid.Cid
}

func (s identityBlobStore) PhysicalBlobIdentity(cid.Cid) cid.Cid {
	return s.physical
}

func TestPhysicalBlobIdentityRequiresTheSameMultihash(t *testing.T) {
	hash, _ := mh.Sum([]byte("aliases"), mh.SHA2_256, -1)
	logical := cid.NewCidV1(0x310002, hash)
	physical := cid.NewCidV1(cid.Raw, hash)
	store := identityBlobStore{physical: physical}
	got, ok := PhysicalBlobIdentity(store, logical)
	if !ok || !got.Equals(physical) {
		t.Fatalf("PhysicalBlobIdentity() = %s, %t; want %s, true", got, ok, physical)
	}
	otherHash, _ := mh.Sum([]byte("other"), mh.SHA2_256, -1)
	store.physical = cid.NewCidV1(cid.Raw, otherHash)
	got, ok = PhysicalBlobIdentity(store, logical)
	if !ok || got.Defined() {
		t.Fatalf("mismatched PhysicalBlobIdentity() = %s, %t; want undefined, true", got, ok)
	}
}
