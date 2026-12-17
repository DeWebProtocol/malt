package lineage

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"

	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

func TestBlockRoundTripAndCanonicalOrder(t *testing.T) {
	parent := cid.MustParse("bafkqaaa")
	want := Block{Parent: parent, Arcs: map[arcset.Path]cid.Cid{"z": parent, "delete": cid.Undef, "": parent}}
	raw, err := want.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(raw)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal(got, err)
	}
	for range 20 {
		again, err := got.MarshalBinary()
		if err != nil || !bytes.Equal(raw, again) {
			t.Fatal("noncanonical encoding", err)
		}
	}
	for _, b := range []Block{{}, {Parent: parent}} {
		raw, _ := b.MarshalBinary()
		got, err := Decode(raw)
		if err != nil || !got.Parent.Equals(b.Parent) || len(got.Arcs) != 0 {
			t.Fatal(got, err)
		}
	}
}

func TestBlockRejectsMalformedData(t *testing.T) {
	raw, _ := (Block{Arcs: map[arcset.Path]cid.Cid{"a": cid.MustParse("bafkqaaa")}}).MarshalBinary()
	for n := 0; n < len(raw); n++ {
		if _, err := Decode(raw[:n]); err == nil {
			t.Fatalf("accepted truncation at %d", n)
		}
	}
	base := appendBytes([]byte(magic), nil)
	entry := func(path string, target []byte) []byte { return appendBytes(appendBytes(nil, []byte(path)), target) }
	cases := [][]byte{
		append(append([]byte(nil), raw...), 0),
		append(append([]byte(nil), base...), 0x80, 0),
		binary.AppendUvarint(append([]byte(nil), base...), ^uint64(0)),
		append(append(append(append([]byte(nil), base...), 2), entry("a", nil)...), entry("a", nil)...),
		append(append(append(append([]byte(nil), base...), 2), entry("z", nil)...), entry("a", nil)...),
		append(append(append([]byte(nil), base...), 1), entry("a", []byte("bad-cid"))...),
	}
	for i, data := range cases {
		if _, err := Decode(data); err == nil {
			t.Fatalf("accepted malformed case %d", i)
		}
	}
}

func FuzzDecode(f *testing.F) {
	empty, _ := (Block{}).MarshalBinary()
	full, _ := (Block{Arcs: map[arcset.Path]cid.Cid{"a": cid.MustParse("bafkqaaa"), "b": cid.Undef}}).MarshalBinary()
	f.Add(empty)
	f.Add(full)
	f.Add([]byte("bad"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		block, err := Decode(raw)
		if err != nil {
			return
		}
		encoded, err := block.MarshalBinary()
		if err != nil || !bytes.Equal(encoded, raw) {
			t.Fatal("accepted noncanonical block", err)
		}
	})
}
