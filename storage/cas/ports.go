// Package casprofile defines the profile-neutral immutable byte ports exposed
// by the gateway. Application meaning remains in native or compatibility
// profiles rather than in the blob backend.
package casprofile

import (
	"context"

	"github.com/dewebprotocol/malt-client/storage"
	cid "github.com/ipfs/go-cid"
)

// PhysicalStore bypasses product ACLs while retaining backend lifecycle
// policy. Presence is used for exact write-disposition accounting. Physical
// reads are an internal backend capability, not a public HTTP byte relay;
// managed object delivery belongs to the edge.
type PhysicalStore interface {
	GetPhysicalBlob(context.Context, cid.Cid) ([]byte, error)
	HasPhysicalBlob(context.Context, cid.Cid) (bool, error)
}

// PhysicalWriter is a trusted owner-local storage capability without managed
// ACL, quota, or ownership metadata. It must not be exposed over managed HTTP.
type PhysicalWriter interface {
	PutPhysicalBlobBatch(context.Context, []backend.Blob) ([]cid.Cid, error)
}
