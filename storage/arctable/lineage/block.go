// Package lineage encodes Gateway's private, immutable ArcTable version blocks.
// These records are storage inputs, not Core wire objects or transition proofs.
package lineage

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"

	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

const magic = "MALTLINEAGE"

// Block contains one version's original storage parent and changed relations.
// An undefined target is a deletion; an absent path inherits from Parent.
// A valid durable block also establishes materialization, including empty deltas.
type Block struct {
	Parent cid.Cid
	Arcs   map[arcset.Path]cid.Cid
}

// MarshalBinary emits sorted, length-delimited entries. The backend's individual
// value limit applies to the whole block; a failed write must not publish it.
func (b Block) MarshalBinary() ([]byte, error) {
	out := append([]byte(nil), magic...)
	out = appendBytes(out, b.Parent.Bytes())
	paths := make([]arcset.Path, 0, len(b.Arcs))
	for path := range b.Arcs {
		paths = append(paths, path)
	}
	sort.Slice(paths, func(i, j int) bool { return paths[i] < paths[j] })
	out = binary.AppendUvarint(out, uint64(len(paths)))
	for _, path := range paths {
		out = appendBytes(out, []byte(path))
		out = appendBytes(out, b.Arcs[path].Bytes())
	}
	return out, nil
}

// Decode rejects malformed, unordered, duplicate and trailing data. Lengths and
// counts are bounded by the supplied bytes before allocation or conversion.
func Decode(raw []byte) (Block, error) {
	if !bytes.HasPrefix(raw, []byte(magic)) {
		return Block{}, fmt.Errorf("invalid lineage block header")
	}
	d := decoder{raw[len(magic):]}
	parent, err := d.cid()
	if err != nil {
		return Block{}, fmt.Errorf("invalid parent version CID: %w", err)
	}
	count, err := d.uint()
	if err != nil || count > uint64(len(d.rest)/2) {
		return Block{}, fmt.Errorf("invalid lineage entry count")
	}
	b := Block{Parent: parent, Arcs: make(map[arcset.Path]cid.Cid, int(count))}
	var previous arcset.Path
	for i := uint64(0); i < count; i++ {
		rawPath, err := d.bytes()
		if err != nil {
			return Block{}, fmt.Errorf("invalid lineage path: %w", err)
		}
		path := arcset.Path(rawPath)
		if i > 0 && path <= previous {
			return Block{}, fmt.Errorf("lineage paths are not strictly ordered")
		}
		target, err := d.cid()
		if err != nil {
			return Block{}, fmt.Errorf("invalid lineage target CID: %w", err)
		}
		b.Arcs[path], previous = target, path
	}
	if len(d.rest) != 0 {
		return Block{}, fmt.Errorf("lineage block has trailing bytes")
	}
	return b, nil
}

func appendBytes(dst, value []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(value)))
	return append(dst, value...)
}

type decoder struct{ rest []byte }

func (d *decoder) uint() (uint64, error) {
	n, size := binary.Uvarint(d.rest)
	if size <= 0 || (size > 1 && d.rest[size-1] == 0) {
		return 0, fmt.Errorf("invalid length encoding")
	}
	d.rest = d.rest[size:]
	return n, nil
}

func (d *decoder) bytes() ([]byte, error) {
	n, err := d.uint()
	if err != nil || n > uint64(len(d.rest)) {
		return nil, fmt.Errorf("truncated field")
	}
	value := d.rest[:int(n)]
	d.rest = d.rest[int(n):]
	return value, nil
}

func (d *decoder) cid() (cid.Cid, error) {
	raw, err := d.bytes()
	if err != nil {
		return cid.Undef, err
	}
	if len(raw) == 0 {
		return cid.Undef, nil
	}
	return cid.Cast(raw)
}
