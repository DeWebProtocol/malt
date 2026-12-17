package embedded

import (
	"context"
	"errors"
	"fmt"

	maltprofile "github.com/dewebprotocol/malt-client/node/profile"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

// PrepareUpdates checks every expected root before returning anything to the
// normal quota, dependency and atomic installation path. Never use the
// mutating ApplyAuthentication here: a late mismatch must leave no writes.
func (s *Service) PrepareUpdates(ctx context.Context, updates []maltprofile.Update) ([]protocol.AuthenticationCandidate, error) {
	release, err := s.acquireReadable(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	budget := newMaterializationTraversalBudget(s.authenticationRecoveryWork())
	// A short sequence of edits can expand to many full snapshots. Bound
	// cumulative retained state separately from the request body and work.
	const maxReplayCharge = 4 * protocol.MaxVerificationJSONBytes
	remaining := uint64(maxReplayCharge)
	lastUse := make(map[cid.Cid]int)
	for i, u := range updates {
		lastUse[u.Base] = i
	}
	produced := make(map[cid.Cid]*authentication.Writer, len(updates))
	candidates := make([]protocol.AuthenticationCandidate, 0, len(updates))
	for i, u := range updates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := budget.Spend(1 + uint64(len(u.Delta.Changes))); err != nil {
			return nil, err
		}
		d, _, err := maltcid.ParseRoot(u.Root)
		if err != nil {
			return nil, authenticationMalformed(err.Error())
		}
		if _, exists := produced[u.Root]; exists {
			return nil, authenticationMalformed("duplicate update Root")
		}
		changes, err := u.Delta.CoreChanges()
		if err != nil {
			return nil, authenticationMalformed(err.Error())
		}
		payload, err := u.Delta.CorePayloadCID()
		if err != nil {
			return nil, authenticationMalformed(err.Error())
		}
		base := produced[u.Base]
		if !u.Base.Defined() {
			base, err = authentication.BuildWriter(ctx, s.engine, engine.State{Descriptor: d})
		} else if base == nil {
			base, err = s.authenticationWriterWithBudget(ctx, u.Base, budget)
			if !errors.Is(err, maltprofile.ErrRootNotMaterialized) && arctable.IsNotFound(err) {
				return nil, s.rootNotMaterialized(u.Base, err)
			}
		}
		if err != nil {
			return nil, err
		}
		next, err := base.Apply(ctx, authentication.Delta{Changes: changes, Count: u.Delta.Count, PayloadCID: payload})
		if err != nil {
			return nil, authenticationMalformed(fmt.Sprintf("update %d: %v", i, err))
		}
		if !next.Root().Equals(u.Root) {
			return nil, authenticationConflict(fmt.Sprintf("update %d computed a different Root", i))
		}
		if err := budget.Spend(next.Len()); err != nil {
			return nil, err
		}
		charge := next.StateCharge()
		if charge > remaining {
			return nil, authenticationMalformed("reconstructed update batch exceeds retained state limit")
		}
		remaining -= charge
		c, err := next.Export(ctx)
		if err != nil {
			return nil, err
		}
		// The empty writer used for bootstrap has no persisted lineage.
		c.Previous = ""
		if u.Base.Defined() {
			c.Previous = u.Base.String()
		}
		if _, staged := produced[u.Base]; staged && lastUse[u.Base] == i {
			produced[u.Base] = nil
		}
		if lastUse[u.Root] <= i {
			next = nil
		}
		produced[u.Root] = next
		candidates = append(candidates, c)
	}
	return candidates, nil
}
