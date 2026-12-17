package backend

import (
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

// InlineBlobPayload recognizes only the canonical empty raw identity value.
// It is a self-contained structural sentinel and needs no physical blob.
func InlineBlobPayload(key cid.Cid) ([]byte, bool) {
	if !key.Defined() {
		return nil, false
	}
	if key.Prefix().Codec != cid.Raw {
		return nil, false
	}
	decoded, err := mh.Decode(key.Hash())
	if err != nil || decoded.Code != mh.IDENTITY || len(decoded.Digest) != 0 {
		return nil, false
	}
	return append([]byte(nil), decoded.Digest...), true
}
