package embedded

import (
	"context"
	"encoding/base64"
	"encoding/hex"

	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-core/auth/arcset/materializer/encoded"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/maltcid"
)

// Each immutable vector owns its complete ArcTable view. In versioned mode an
// unversioned Update replaces that view; sharing one namespace between vectors
// would therefore retain only the last vector written. NodeRef-qualified
// namespaces also preserve independent vectors in overwrite mode.
type durableAuthenticationNodes struct {
	table arctable.ArcTable
	scope string
}

func (n durableAuthenticationNodes) node(ref maltcid.NodeRef) (encoded.Nodes, error) {
	raw, err := ref.Bytes()
	if err != nil {
		return encoded.Nodes{}, err
	}
	namespace := "gateway/auth-nodes/" + base64.RawURLEncoding.EncodeToString([]byte(n.scope)) + "/" + hex.EncodeToString(raw)
	return encoded.Nodes{Lookup: n.table, Updater: n.table, Scope: namespace}, nil
}

func (n durableAuthenticationNodes) GetNode(ctx context.Context, ref maltcid.NodeRef) ([]commitment.Cell, error) {
	node, err := n.node(ref)
	if err != nil {
		return nil, err
	}
	return node.GetNode(ctx, ref)
}

func (n durableAuthenticationNodes) PutNode(ctx context.Context, ref maltcid.NodeRef, cells []commitment.Cell) error {
	node, err := n.node(ref)
	if err != nil {
		return err
	}
	return node.PutNode(ctx, ref, cells)
}
