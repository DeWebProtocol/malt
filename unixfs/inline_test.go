package unixfs_test

import (
	"bytes"
	"testing"

	"github.com/dewebprotocol/malt-client/unixfs"
	model "github.com/dewebprotocol/malt-client/unixfs/model"
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

func TestInlineFileTransitions(t *testing.T) {
	for _, kind := range []unixfs.LayoutKind{unixfs.LayoutFlatV1, unixfs.LayoutRootedV1} {
		t.Run(string(kind), func(t *testing.T) {
			layout, err := unixfs.NewLayout(kind)
			if err != nil {
				t.Fatal(err)
			}
			remote := newRealRemote(t)
			w, err := unixfs.NewWriter(unixfs.WriterOptions{Remote: remote, Blocks: remote, Roots: remote, Layout: layout, InlineRaw: true})
			if err != nil {
				t.Fatal(err)
			}
			start, err := w.EmptyDirectory(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			root := start.CandidateRoot
			history := map[cid.Cid][]byte{}
			for _, size := range []int{0, 64, 65, 3} {
				expected := bytes.Repeat([]byte("x"), size)
				result, err := w.AddFile(t.Context(), root, "records/sample.json", expected)
				if err != nil {
					t.Fatal(err)
				}
				root = result.CandidateRoot
				history[root] = expected
				read, err := w.ReadFile(t.Context(), root, "records/sample.json")
				if err != nil || !bytes.Equal(read.Body, expected) || result.Accepted {
					t.Fatal(size, err)
				}
				body, inline, err := model.InlineFile(read.Target)
				if err != nil || inline != (size <= 64) {
					t.Fatal(size, inline, err)
				}
				if inline {
					if !bytes.Equal(body, expected) {
						t.Fatal("changed bytes")
					}
					if _, err := remote.Get(t.Context(), read.Target); err == nil {
						t.Fatal("unexpected CAS payload")
					}
				}
			}
			for root, expected := range history {
				read, err := w.ReadFileRange(t.Context(), root, "records/sample.json", 1, 2)
				if err != nil || !bytes.Equal(read.Body, expected[min(1, len(expected)):min(3, len(expected))]) {
					t.Fatal("historical slice", err)
				}
			}
			if _, err := w.AddFileSized(t.Context(), root, "other", bytes.NewReader([]byte("a")), 2); err == nil {
				t.Fatal("short input accepted")
			}
		})
	}
}

func TestInlineFileLimits(t *testing.T) {
	data := make([]byte, 65)
	if _, err := model.InlineRaw(data); err == nil {
		t.Fatal("oversized write")
	}
	hash, _ := mh.Encode(data, mh.IDENTITY)
	if _, _, err := model.InlineFile(cid.NewCidV1(cid.Raw, hash)); err == nil {
		t.Fatal("oversized read")
	}
}
