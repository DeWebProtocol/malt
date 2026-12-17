package backend

import (
	"testing"

	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

func TestInlineBlobPayloadAcceptsOnlyCanonicalEmptyRawIdentity(t *testing.T) {
	emptyHash, err := mh.Encode(nil, mh.IDENTITY)
	if err != nil {
		t.Fatal(err)
	}
	empty := cid.NewCidV1(cid.Raw, emptyHash)
	if data, ok := InlineBlobPayload(empty); !ok || len(data) != 0 {
		t.Fatalf("empty raw identity = %x, %t", data, ok)
	}
	nonEmptyHash, err := mh.Encode([]byte("x"), mh.IDENTITY)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := InlineBlobPayload(cid.NewCidV1(cid.Raw, nonEmptyHash)); ok {
		t.Fatal("non-empty raw identity was treated as implicit")
	}
	if _, ok := InlineBlobPayload(cid.Undef); ok {
		t.Fatal("undefined CID was treated as implicit")
	}
}
