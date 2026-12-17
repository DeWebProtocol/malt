// Package maltprofile defines transport-neutral node ports for the
// native MALT profile. Canonical authentication requests, candidates, and receipts are
// owned by MALT core; this package only selects the capabilities consumed by
// node services.
package maltprofile

import (
	"context"
	"errors"

	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

// ErrRootNotMaterialized reports that a typed MALT root does not have the
// complete physical state required to serve and validate it in this Gateway
// execution scope. Callers may use errors.Is to map this condition without
// depending on a concrete backend's storage errors.
var ErrRootNotMaterialized = errors.New("MALT root is not materialized")

// RootManager exposes untrusted materialization state for
// Bucket head management and deterministic merge planning. It is not a proof
// or client trust capability.
type RootManager interface {
	SnapshotAuthentication(context.Context, cid.Cid) (engine.State, error)
	BuildAuthentication(context.Context, engine.State) (cid.Cid, error)
	ApplyAuthentication(context.Context, cid.Cid, authentication.Delta) (cid.Cid, error)
	RequireMaterializedRoot(context.Context, cid.Cid) error
	ValidateMaterializedRoot(context.Context, cid.Cid) error
	ValidateMaterializedRoots(context.Context, []cid.Cid) error
	CreateReachableSnapshots(context.Context, cid.Cid) error
	MaterializeHead(context.Context, string, uint64, cid.Cid) error
	PreparePublication(context.Context, cid.Cid) error
}
