package transport

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"sort"
	"sync"

	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	cid "github.com/ipfs/go-cid"
)

// These are HTTP envelopes. Core defines the actual delta and receipt.
type update struct {
	Base  string                       `json:"r0"`
	Root  string                       `json:"r1"`
	Delta protocol.AuthenticationDelta `json:"delta"`
}
type batchChanges struct {
	Digest        string   `json:"digest"`
	TransactionID string   `json:"transaction_id"`
	Updates       []update `json:"updates"`
}
type updateBatch struct {
	Base  string       `json:"r0"`
	Root  string       `json:"r1"`
	Delta batchChanges `json:"delta"`
}

// Keep only detached relations for constructing outgoing diffs. Never serve
// these as reads, or as evidence of storage or trust. The gateway checks each
// expected old target against its own base and recomputes the requested Root.
type beforeImages struct {
	mu     sync.Mutex
	states map[string]engine.State
	bytes  int
}

func (b *beforeImages) remember(root string, state engine.State) {
	const limit = 16 << 20
	size := 256 + len(root) + state.PayloadCID.ByteLen()
	if size > limit {
		return
	}
	for _, e := range state.Entries {
		size += 96 + len(e.Label) + e.Target.ByteLen()
		if size > limit {
			return
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.states[root]; ok {
		return
	}
	if b.states == nil || b.bytes+size > limit || len(b.states) >= 256 {
		b.states = make(map[string]engine.State)
		b.bytes = 0
	}
	entries := make([]engine.Entry, len(state.Entries))
	for i, e := range state.Entries {
		entries[i] = engine.Entry{Label: bytes.Clone(e.Label), Target: e.Target}
	}
	state.Entries = entries
	b.states[root] = state
	b.bytes += size
}

func (b *beforeImages) get(root string) (engine.State, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.states[root]
	return s, ok
}

func (c *Client) outgoingUpdate(ctx context.Context, candidate protocol.AuthenticationCandidate, staged map[string]engine.State) (update, error) {
	if err := ctx.Err(); err != nil {
		return update{}, err
	}
	if err := candidate.Validate(); err != nil {
		return update{}, err
	}
	var base engine.State
	previous := candidate.Previous
	if previous != "" {
		previous = cid.MustParse(previous).String()
		var found bool
		base, found = staged[previous]
		if !found {
			base, found = c.before.get(previous)
		}
		if !found {
			w, err := c.updateBase(ctx, cid.MustParse(previous))
			if err != nil {
				return update{}, err
			}
			base, err = w.State(ctx)
			if err != nil {
				return update{}, err
			}
			c.before.remember(previous, base)
		}
		if base.Descriptor != candidate.State.Descriptor {
			return update{}, fmt.Errorf("cannot change authentication descriptor within a delta")
		}
	}
	delta, err := relationDelta(base, candidate.State)
	return update{Base: previous, Root: cid.MustParse(candidate.Root).String(), Delta: delta}, err
}

// Use original bytes, including empty labels. Explicit List deletions let
// Core derive extent from the remaining bindings, including sparse tails.
func relationDelta(before, after engine.State) (protocol.AuthenticationDelta, error) {
	d := protocol.AuthenticationDelta{Profile: protocol.AuthenticationDeltaProfile, Changes: []protocol.AuthenticationChange{}}
	old := make(map[string]cid.Cid, len(before.Entries))
	for _, e := range before.Entries {
		old[string(e.Label)] = e.Target
	}
	seen := make(map[string]bool, len(after.Entries))
	for _, e := range after.Entries {
		key := string(e.Label)
		if seen[key] {
			return d, fmt.Errorf("duplicate update label")
		}
		seen[key] = true
		prior := old[key]
		delete(old, key)
		if prior.Equals(e.Target) {
			continue
		}
		target := e.Target.String()
		change := protocol.AuthenticationChange{Label: e.Label, After: &target}
		if prior.Defined() {
			text := prior.String()
			change.Before = &text
		}
		d.Changes = append(d.Changes, change)
	}
	for key, value := range old {
		prior := value.String()
		d.Changes = append(d.Changes, protocol.AuthenticationChange{Label: []byte(key), Before: &prior})
	}
	sort.Slice(d.Changes, func(i, j int) bool { return bytes.Compare(d.Changes[i].Label, d.Changes[j].Label) < 0 })
	if !before.PayloadCID.Equals(after.PayloadCID) {
		if after.Descriptor.Layout != maltcid.List {
			return d, fmt.Errorf("Map cannot carry List metadata")
		}
		payload := ""
		if after.PayloadCID.Defined() {
			payload = after.PayloadCID.String()
		}
		d.PayloadCID = &payload
	}
	_, err := d.CoreChanges()
	return d, err
}

// SubmitUpdate sends a locally computed root and its delta without exporting
// authentication nodes. An undefined base denotes creation.
func (c *Client) SubmitUpdate(ctx context.Context, base, root cid.Cid, delta protocol.AuthenticationDelta) (cid.Cid, error) {
	if _, _, err := maltcid.ParseRoot(root); err != nil {
		return cid.Undef, err
	}
	if _, err := delta.CoreChanges(); err != nil {
		return cid.Undef, err
	}
	op := update{Root: root.String(), Delta: delta}
	if base.Defined() {
		if _, _, err := maltcid.ParseRoot(base); err != nil {
			return cid.Undef, err
		}
		op.Base = base.String()
	}
	return c.sendUpdate(ctx, op)
}

func (c *Client) sendUpdate(ctx context.Context, op update) (cid.Cid, error) {
	var receipt struct {
		Profile string `json:"profile"`
		Root    string `json:"root"`
	}
	if err := c.doNative(ctx, http.MethodPost, "/v1/authentication/updates", nil, op, &receipt); err != nil {
		return cid.Undef, err
	}
	if receipt.Profile != protocol.AuthenticationProfile || receipt.Root != op.Root {
		return cid.Undef, fmt.Errorf("update receipt changed candidate Root")
	}
	return cid.Decode(receipt.Root)
}
