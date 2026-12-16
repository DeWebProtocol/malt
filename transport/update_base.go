package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"

	"github.com/dewebprotocol/malt-core/auth/commitment/ipa"
	"github.com/dewebprotocol/malt-core/auth/commitment/kzg"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

// Lazy, immutable parameters only. Never cache a remote trust decision.
var kzgInputs = sync.OnceValues(func() (*engine.Engine, error) {
	scheme, err := kzg.NewScheme()
	return inputEngine(scheme, err)
})
var ipaInputs = sync.OnceValues(func() (*engine.Engine, error) {
	scheme, err := ipa.NewCommitterScheme(ipa.ProfileCompact)
	return inputEngine(scheme, err)
})

func inputEngine(profile engine.Profile, err error) (*engine.Engine, error) {
	if err != nil {
		return nil, err
	}
	registry := engine.NewRegistry()
	if err := registry.Register(profile); err != nil {
		return nil, err
	}
	return engine.New(registry), nil
}

// AuthenticationCandidate implements the in-process Node API. Cold reads
// transfer an insert-only delta. Recompute the caller-selected root locally
// before exposing the state or using it to compile future changes.
func (c *Client) AuthenticationCandidate(ctx context.Context, root cid.Cid) (*protocol.AuthenticationCandidate, error) {
	w, err := c.updateBase(ctx, root)
	if err != nil {
		return nil, err
	}
	candidate, err := w.Export(ctx)
	if err != nil {
		return nil, err
	}
	c.before.remember(candidate.Root, candidate.State)
	return &candidate, nil
}

func (c *Client) updateBase(ctx context.Context, root cid.Cid) (*authentication.Writer, error) {
	d, _, err := maltcid.ParseRoot(root)
	if err != nil {
		return nil, err
	}
	var wire struct {
		Base  *string         `json:"r0"`
		Root  string          `json:"r1"`
		Delta json.RawMessage `json:"delta"`
	}
	if err := c.doNative(ctx, http.MethodGet, "/v1/authentication/updates/"+url.PathEscape(root.String()), nil, nil, &wire); err != nil {
		return nil, err
	}
	if wire.Base == nil || *wire.Base != "" || wire.Root != root.String() {
		return nil, fmt.Errorf("incorrect cold update root pair")
	}
	delta, err := protocol.DecodeAuthenticationDelta(wire.Delta)
	if err != nil {
		return nil, err
	}
	changes, err := delta.CoreChanges()
	if err != nil {
		return nil, err
	}
	if delta.Count != nil {
		return nil, fmt.Errorf("unexpected cold update count")
	}
	state := engine.State{Descriptor: d, Entries: make([]engine.Entry, len(changes))}
	for i, ch := range changes {
		if ch.Before.Defined() || !ch.After.Defined() {
			return nil, fmt.Errorf("expected only insertions for an empty base")
		}
		state.Entries[i] = engine.Entry{Label: ch.Label, Target: ch.After}
	}
	payload, err := delta.CorePayloadCID()
	if err != nil {
		return nil, err
	}
	if payload != nil {
		if !payload.Defined() || d.Layout != maltcid.List {
			return nil, fmt.Errorf("unexpected cold update payload")
		}
		state.PayloadCID = *payload
	}
	var e *engine.Engine
	switch d.Profile {
	case maltcid.IPA256:
		e, err = ipaInputs()
	case maltcid.KZG4096:
		e, err = kzgInputs()
	default:
		return nil, fmt.Errorf("unsupported update profile")
	}
	if err != nil {
		return nil, err
	}
	w, err := authentication.BuildWriter(ctx, e, state)
	if err != nil {
		return nil, err
	}
	if !w.Root().Equals(root) {
		return nil, fmt.Errorf("cold update does not match selected Root")
	}
	return w, nil
}
