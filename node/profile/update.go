package maltprofile

import (
	"context"

	"github.com/dewebprotocol/malt-core/protocol"
	cid "github.com/ipfs/go-cid"
)

// Update is a single operation on a caller-selected immutable base. An
// undefined base selects an empty ArcSet with the descriptor of Root.
type Update struct {
	Base, Root cid.Cid
	Delta      protocol.AuthenticationDelta
}

// UpdatePlanner reconstructs a batch privately. It never publishes, persists,
// or installs a candidate in the service cache before policy checks.
type UpdatePlanner interface {
	PrepareUpdates(context.Context, []Update) ([]protocol.AuthenticationCandidate, error)
}
