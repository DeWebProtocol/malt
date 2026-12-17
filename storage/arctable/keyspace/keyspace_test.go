package keyspace

import (
	"bytes"
	"testing"

	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

func TestStructuredKeysDoNotCollide(t *testing.T) {
	version := testCID(t, "version")
	path := arcset.CanonicalizePath("path")
	keys := [][]byte{
		OverwriteArcKey("a:b", path),
		OverwriteArcKey("a", arcset.CanonicalizePath("b:path")),
		OverwriteCurrentRootKey("a:b"),
		VersionBlockKey("a:b", version),
		CompleteArcKey("a:b", version, path),
		CompleteViewKey("a:b", version),
		MaterializedHeadKey("a:b", "main"),
		HeadArcKey("a:b", "main", 1, path),
		HeadArcKey("a:b", "fork", 1, path),
		HeadArcKey("a:b", "main", 2, path),
		BloomNamespaceMetaKey("a:b"),
		BloomFilterKey("a:b"),
	}

	for i := range keys {
		for j := i + 1; j < len(keys); j++ {
			if bytes.Equal(keys[i], keys[j]) {
				t.Fatalf("keys %d and %d collide: %x", i, j, keys[i])
			}
		}
	}
}

func TestArcKeysShareOnlyTheirTypedPrefix(t *testing.T) {
	version := testCID(t, "version")
	for _, test := range []struct {
		prefix []byte
		key    []byte
		path   string
	}{
		{OverwriteArcPrefix("namespace"), OverwriteArcKey("namespace", "a:b"), "a:b"},
		{CompleteArcPrefix("namespace", version), CompleteArcKey("namespace", version, "a:b"), "a:b"},
		{HeadArcPrefix("namespace", "main", 1), HeadArcKey("namespace", "main", 1, "a:b"), "a:b"},
	} {
		if !bytes.HasPrefix(test.key, test.prefix) {
			t.Fatalf("key %x does not start with prefix %x", test.key, test.prefix)
		}
		if got := string(test.key[len(test.prefix):]); got != test.path {
			t.Fatalf("path suffix = %q, want %q", got, test.path)
		}
	}
}

func TestIsKey(t *testing.T) {
	if !IsKey(BloomFilterKey("namespace")) {
		t.Fatal("typed Bloom key was not recognized")
	}
	for _, key := range [][]byte{
		nil,
		[]byte("root:legacy"),
		append(append([]byte(nil), tablePrefix...), 0xff),
	} {
		if IsKey(key) {
			t.Fatalf("foreign key %x was recognized", key)
		}
	}
}

func TestClassifyReturnsExactTypedFamily(t *testing.T) {
	version := testCID(t, "version")
	tests := []struct {
		key  []byte
		kind Kind
	}{
		{OverwriteArcKey("scope", "path"), KindOverwriteArc},
		{OverwriteCurrentRootKey("scope"), KindOverwriteCurrentRoot},
		{VersionBlockKey("scope", version), KindVersionBlock},
		{BloomNamespaceMetaKey("scope"), KindBloomNamespaceMeta},
		{BloomFilterKey("scope"), KindBloomFilter},
		{CompleteArcKey("scope", version, "path"), KindCompleteArc},
		{CompleteViewKey("scope", version), KindCompleteView},
		{MaterializedHeadKey("scope", "main"), KindMaterializedHead},
		{HeadArcKey("scope", "main", 1, "path"), KindHeadArc},
	}
	for _, test := range tests {
		if kind, ok := Classify(test.key); !ok || kind != test.kind {
			t.Fatalf("Classify(%x) = %d,%t; want %d,true", test.key, kind, ok, test.kind)
		}
	}
	if _, ok := Classify([]byte("foreign")); ok {
		t.Fatal("Classify accepted foreign key")
	}
}

func testCID(t *testing.T, value string) cid.Cid {
	t.Helper()
	hash, err := mh.Sum([]byte(value), mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	return cid.NewCidV1(cid.Raw, hash)
}
