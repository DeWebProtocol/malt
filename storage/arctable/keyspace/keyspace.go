// Package keyspace defines the private persistent key schema shared by the
// Gateway ArcTable implementations and their Bloom filters.
//
// ArcTable has one current typed keyspace. Pre-release layouts are replaced
// directly, without format versions, migrations or compatibility readers.
package keyspace

import (
	"bytes"
	"encoding/binary"

	"github.com/dewebprotocol/malt-core/auth/arcset"
	cid "github.com/ipfs/go-cid"
)

var tablePrefix = []byte("\x00arctable")

const (
	kindOverwriteArc byte = iota + 1
	kindOverwriteCurrentRoot
	kindVersionBlock
	kindBloomNamespaceMeta
	kindBloomFilter
	kindCompleteArc
	kindCompleteView
	kindMaterializedHead
	kindHeadArc
)

// Kind identifies one typed key family in the private ArcTable keyspace.
// It is exposed for storage inspection so callers can
// classify durable bytes without duplicating the binary key schema.
type Kind byte

const (
	KindOverwriteArc         Kind = Kind(kindOverwriteArc)
	KindOverwriteCurrentRoot Kind = Kind(kindOverwriteCurrentRoot)
	KindVersionBlock         Kind = Kind(kindVersionBlock)
	KindBloomNamespaceMeta   Kind = Kind(kindBloomNamespaceMeta)
	KindBloomFilter          Kind = Kind(kindBloomFilter)
	KindCompleteArc          Kind = Kind(kindCompleteArc)
	KindCompleteView         Kind = Kind(kindCompleteView)
	KindMaterializedHead     Kind = Kind(kindMaterializedHead)
	KindHeadArc              Kind = Kind(kindHeadArc)
)

// OverwriteArcPrefix returns the prefix for all overwrite arcs in namespace.
func OverwriteArcPrefix(namespace string) []byte {
	return namespaceKey(kindOverwriteArc, namespace)
}

// OverwriteArcKey returns the key for an overwrite arc.
func OverwriteArcKey(namespace string, path arcset.Path) []byte {
	return append(OverwriteArcPrefix(namespace), path.String()...)
}

// OverwriteCurrentRootKey returns the namespace-local current-root metadata key.
func OverwriteCurrentRootKey(namespace string) []byte {
	return namespaceKey(kindOverwriteCurrentRoot, namespace)
}

// VersionBlockPrefix selects all generic lineage blocks in a namespace.
func VersionBlockPrefix(namespace string) []byte { return namespaceKey(kindVersionBlock, namespace) }

// VersionBlockKey selects the immutable parent-and-delta block of one version.
func VersionBlockKey(namespace string, version cid.Cid) []byte {
	return appendComponent(VersionBlockPrefix(namespace), version.Bytes())
}

// CompleteArcPrefix stores the immutable complete arcs retained by a Snapshot.
func CompleteArcPrefix(namespace string, root cid.Cid) []byte {
	return appendComponent(namespaceKey(kindCompleteArc, namespace), root.Bytes())
}

func CompleteArcKey(namespace string, root cid.Cid, path arcset.Path) []byte {
	return append(CompleteArcPrefix(namespace, root), path.String()...)
}

// CompleteViewKey records the explicit snapshot pin and named head owners.
func CompleteViewKey(namespace string, root cid.Cid) []byte {
	return appendComponent(namespaceKey(kindCompleteView, namespace), root.Bytes())
}

func MaterializedHeadKey(namespace, name string) []byte {
	return appendComponent(namespaceKey(kindMaterializedHead, namespace), []byte(name))
}

// HeadArcPrefix selects one mutable view slot owned exclusively by a named head.
// The slot stays stable as its current Root advances. Metadata never occupies
// a user arc path; @current lives in MaterializedHeadKey.
func HeadArcPrefix(namespace, name string, slot uint64) []byte {
	key := appendComponent(namespaceKey(kindHeadArc, namespace), []byte(name))
	return binary.AppendUvarint(key, slot)
}

func HeadArcKey(namespace, name string, slot uint64, path arcset.Path) []byte {
	return append(HeadArcPrefix(namespace, name, slot), path.String()...)
}

// BloomNamespaceMetaKey returns the Bloom namespace metadata key.
func BloomNamespaceMetaKey(namespace string) []byte {
	return namespaceKey(kindBloomNamespaceMeta, namespace)
}

// BloomFilterKey returns the persisted Bloom filter key.
func BloomFilterKey(namespace string) []byte {
	return namespaceKey(kindBloomFilter, namespace)
}

// IsKey reports whether key belongs to the ArcTable keyspace.
func IsKey(key []byte) bool {
	_, ok := Classify(key)
	return ok
}

// Classify returns the typed ArcTable key family without decoding any
// namespace or root component.
func Classify(key []byte) (Kind, bool) {
	if len(key) <= len(tablePrefix) || !bytes.HasPrefix(key, tablePrefix) {
		return 0, false
	}
	kind := Kind(key[len(tablePrefix)])
	return kind, kind >= KindOverwriteArc && kind <= KindHeadArc
}

func namespaceKey(kind byte, namespace string) []byte {
	key := make([]byte, 0, len(tablePrefix)+1+binary.MaxVarintLen64+len(namespace))
	key = append(key, tablePrefix...)
	key = append(key, kind)
	return appendComponent(key, []byte(namespace))
}

func appendComponent(key, component []byte) []byte {
	key = binary.AppendUvarint(key, uint64(len(component)))
	return append(key, component...)
}
