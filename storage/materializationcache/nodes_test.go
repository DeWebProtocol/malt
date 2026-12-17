package materializationcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/arcset/materializer"
	nodesmemory "github.com/dewebprotocol/malt-core/auth/arcset/materializer/memory"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/auth/commitment/ipa"
	"github.com/dewebprotocol/malt-core/auth/coordinate"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
)

type borrowedNodes struct {
	cells []commitment.Cell
	calls int
}

func (n *borrowedNodes) GetNode(_ context.Context, ref maltcid.NodeRef) ([]commitment.Cell, error) {
	n.calls++
	clear(ref.Commitment)
	return n.cells, nil
}

func TestTypedCacheOwnsCellsAndPreservesScopeIsolation(t *testing.T) {
	backends := cacheTestBackends(t)
	ref, cells := cacheTestNode(t, backends, map[int]cid.Cid{1: cid.MustParse("bafkqaaa")})
	source := &borrowedNodes{cells: commitment.CloneCells(cells)}
	cache, err := New(t.Context(), memory.New(), DefaultConfig(), backends)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	originalRef := bytes.Clone(ref.Commitment)
	lookup := cache.Wrap("first", source)
	first, err := lookup.GetNode(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	for i, cell := range first {
		if len(cell) > 0 {
			cell[0] ^= 1
			source.cells[i][0] ^= 1
			break
		}
	}
	second, err := lookup.GetNode(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	assertCacheValues(t, second, cells)
	if !bytes.Equal(originalRef, ref.Commitment) || source.calls != 1 {
		t.Fatal("source changed reference or cached vector")
	}
	other := &countingNodes{}
	if _, err := cache.Wrap("second", other).GetNode(t.Context(), ref); !errors.Is(err, materializer.ErrIncomplete) {
		t.Fatalf("scope crossed or incomplete source accepted: %v", err)
	}
	other.values = cells
	got, err := cache.Wrap("second", other).GetNode(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	assertCacheValues(t, got, cells)
	if other.calls() != 2 {
		t.Fatal("incomplete source was cached")
	}
}

func TestTypedRecordBindsReferenceAndVersion(t *testing.T) {
	ref, cells := cacheTestNode(t, cacheTestBackends(t), nil)
	record, err := newNodeRecord(ref, cells)
	if err != nil {
		t.Fatal(err)
	}
	packed, err := encodeNodeRecord(record)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeNodeRecord(packed, ref)
	if err != nil {
		t.Fatal(err)
	}
	assertCacheValues(t, decoded.result(), cells)
	other := ref
	other.Layout = maltcid.List
	if _, err := decodeNodeRecord(packed, other); err == nil {
		t.Fatal("record accepted a different node layout")
	}
	// Even checksum-valid data from an obsolete record version is a cache miss.
	for version := byte(1); version < recordVersion; version++ {
		packed[len(recordMagic)] = version
		checksum := sha256.Sum256(packed[:len(packed)-sha256.Size])
		copy(packed[len(packed)-sha256.Size:], checksum[:])
		if _, err := decodeNodeRecord(packed, ref); err == nil {
			t.Fatalf("obsolete record version %d accepted", version)
		}
	}
}

func TestTypedRecordRejectsInvalidCellLengths(t *testing.T) {
	ref, cells := cacheTestNode(t, cacheTestBackends(t), map[int]cid.Cid{1: cid.MustParse("bafkqaaa")})
	record, err := newNodeRecord(ref, cells)
	if err != nil {
		t.Fatal(err)
	}
	packed, err := encodeNodeRecord(record)
	if err != nil {
		t.Fatal(err)
	}
	refBytes, err := ref.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	lengthOffset := len(recordMagic) + 1 + 2 + 2 + len(refBytes) + 2 + 2
	for _, length := range []uint32{0, ^uint32(0)} {
		invalid := bytes.Clone(packed)
		binary.BigEndian.PutUint32(invalid[lengthOffset:lengthOffset+4], length)
		checksum := sha256.Sum256(invalid[:len(invalid)-sha256.Size])
		copy(invalid[len(invalid)-sha256.Size:], checksum[:])
		if _, err := decodeNodeRecord(invalid, ref); err == nil {
			t.Fatalf("invalid cell length %d accepted", length)
		}
	}
	// A partial length field must fail even when the record checksum is valid.
	truncated := bytes.Clone(packed[:lengthOffset+3])
	checksum := sha256.Sum256(truncated)
	truncated = append(truncated, checksum[:]...)
	if _, err := decodeNodeRecord(truncated, ref); err == nil {
		t.Fatal("truncated cell length accepted")
	}
}

func TestTypedCacheSupportsIPA(t *testing.T) {
	scheme, err := ipa.NewCommitterScheme(ipa.ProfileDirect)
	if err != nil {
		t.Fatal(err)
	}
	profiles := engine.NewRegistry()
	if err := profiles.Register(scheme); err != nil {
		t.Fatal(err)
	}
	e := engine.New(profiles)
	nodes := nodesmemory.NewNodes()
	state := engine.State{Descriptor: maltcid.RootDescriptor{DerivationProfile: uint8(derivation.Direct), Layout: maltcid.List, Profile: maltcid.IPA256}, Entries: []engine.Entry{{Label: coordinate.EncodeIndex(0), Target: cid.MustParse("bafkqaaa")}}}
	root, err := e.Build(t.Context(), state, nodes)
	if err != nil {
		t.Fatal(err)
	}
	ref, _, _ := maltcid.RootNode(root)
	cells, err := nodes.GetNode(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := New(t.Context(), memory.New(), DefaultConfig(), map[maltcid.BackendKind]commitment.Backend{maltcid.BackendKindIPA: scheme})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	source := &countingNodes{values: cells}
	for range 2 {
		got, err := cache.Wrap("ipa", source).GetNode(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		assertCacheValues(t, got, cells)
	}
	if source.calls() != 1 {
		t.Fatal("IPA vector was not admitted")
	}
}
