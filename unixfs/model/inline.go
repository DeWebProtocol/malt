package unixfs

import (
	"errors"

	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

// InlineRawLimit is the portable raw identity bound for ordinary Map files.
// Keep the encoding interoperable with MIP-1015 while using the pinned SDK.
const InlineRawLimit = 64

func InlineRaw(data []byte) (cid.Cid, error) {
	if len(data) > InlineRawLimit {
		return cid.Undef, errors.New("inline file exceeds 64 bytes")
	}
	hash, err := mh.Encode(data, mh.IDENTITY)
	if err != nil {
		return cid.Undef, err
	}
	return cid.NewCidV1(cid.Raw, hash), nil
}

// InlineFile distinguishes an empty file from an external reference. A raw
// identity outside the profile must not fall through to external storage.
func InlineFile(key cid.Cid) ([]byte, bool, error) {
	if !key.Defined() || key.Type() != cid.Raw || key.Prefix().MhType != mh.IDENTITY {
		return nil, false, nil
	}
	if key.ByteLen() > InlineRawLimit+4 {
		return nil, false, errors.New("oversized inline file")
	}
	b := key.Bytes()
	if len(b) < 4 || b[0] != 1 || b[1] != cid.Raw || b[2] != 0 || int(b[3]) != len(b)-4 {
		return nil, false, errors.New("noncanonical inline file")
	}
	return b[4:], true, nil
}
