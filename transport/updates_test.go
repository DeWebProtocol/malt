package transport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dewebprotocol/malt-core/auth/coordinate"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	cid "github.com/ipfs/go-cid"
)

type updateRoundTrip func(*http.Request) (*http.Response, error)

func (fn updateRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestEmptyLabelRejectedBeforeTransport(t *testing.T) {
	rt := updateRoundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("empty label reached HTTP transport")
		return nil, nil
	})
	client, err := New(Options{BaseURL: "https://gateway.invalid", HTTPClient: &http.Client{Transport: rt}})
	if err != nil {
		t.Fatal(err)
	}
	d := maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}
	root, err := maltcid.NewRoot(d, bytes.Repeat([]byte{1}, 48))
	if err != nil {
		t.Fatal(err)
	}
	target := cid.MustParse("bafkqaaa")
	value := target.String()
	candidate := protocol.AuthenticationCandidate{
		Profile: protocol.AuthenticationProfile, Root: root.String(),
		State: engine.State{Descriptor: d, Entries: []engine.Entry{{Label: []byte{}, Target: target}}},
	}
	if _, err := client.MaterializeAuthentication(t.Context(), candidate); err == nil {
		t.Fatal("accepted empty candidate label")
	}
	batch := protocol.AuthenticationBatch{
		Profile: protocol.AuthenticationBatchProfile, TransactionID: "empty-label",
		Base: root.String(), Root: root.String(), Candidates: []protocol.AuthenticationCandidate{candidate},
	}
	if _, err := client.MaterializeAuthenticationBatch(t.Context(), batch); err == nil {
		t.Fatal("accepted empty batch label")
	}
	delta := protocol.AuthenticationDelta{
		Profile: protocol.AuthenticationDeltaProfile, Changes: []protocol.AuthenticationChange{{Label: []byte{}, After: &value}},
	}
	if _, err := client.SubmitUpdate(t.Context(), cid.Undef, root, delta); err == nil {
		t.Fatal("accepted empty delta label")
	}
}

func TestUpdateBodiesUseOnlyChangedBindings(t *testing.T) {
	descriptor := maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}
	candidate := func(mark byte) protocol.AuthenticationCandidate {
		root, err := maltcid.NewRoot(descriptor, bytes.Repeat([]byte{mark}, 48))
		if err != nil {
			t.Fatal(err)
		}
		c := protocol.AuthenticationCandidate{Profile: protocol.AuthenticationProfile, Root: root.String(), State: engine.State{Descriptor: descriptor}, Nodes: []protocol.AuthenticationNode{{Cells: make([][]byte, 4096)}}}
		for i := range 1000 {
			c.State.Entries = append(c.State.Entries, engine.Entry{Label: []byte(fmt.Sprint(i)), Target: cid.MustParse("bafkqaaa")})
		}
		return c
	}
	base, next := candidate(1), candidate(2)
	next.Previous = base.Root
	target, err := (cid.Prefix{Codec: cid.Raw, Version: 1, MhType: 18, MhLength: -1}).Sum([]byte("replacement"))
	if err != nil {
		t.Fatal(err)
	}
	next.State.Entries[9].Target = target
	batch := protocol.AuthenticationBatch{Profile: protocol.AuthenticationBatchProfile, Base: base.Root, Root: next.Root, TransactionID: "write", Candidates: []protocol.AuthenticationCandidate{next}}
	digest, err := batch.Digest()
	if err != nil {
		t.Fatal(err)
	}
	sent := 0
	rt := updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		sent++
		if r.Method != http.MethodPost {
			t.Fatalf("unexpected read %s", r.URL)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != 3 || fields["r0"] == nil || fields["r1"] == nil || fields["delta"] == nil {
			t.Fatalf("bad envelope %s", raw)
		}
		for _, key := range []string{"nodes", "cells", "state", "candidates"} {
			if bytes.Contains(raw, []byte("\""+key+"\"")) {
				t.Fatalf("unexpected %s", key)
			}
		}
		w := httptest.NewRecorder()
		var op update
		switch r.URL.Path {
		case "/v1/authentication/updates":
			if err := json.Unmarshal(raw, &op); err != nil {
				t.Fatal(err)
			}
			json.NewEncoder(w).Encode(map[string]string{"profile": protocol.AuthenticationProfile, "root": op.Root})
		case "/v1/authentication/update-batches":
			var body updateBatch
			if err := json.Unmarshal(raw, &body); err != nil || body.Delta.Digest != digest || len(body.Delta.Updates) != 1 {
				t.Fatal("invalid batch")
			}
			op = body.Delta.Updates[0]
			json.NewEncoder(w).Encode(protocol.AuthenticationReceipt{Profile: protocol.AuthenticationReceiptProfile, TransactionID: batch.TransactionID, Root: batch.Root, Base: batch.Base, Digest: digest, DurableBoundary: "test"})
		default:
			t.Fatalf("unexpected path %s", r.URL)
		}
		if sent == 1 {
			if op.Base != "" || op.Root != base.Root || len(op.Delta.Changes) != 1000 {
				t.Fatal("invalid creation")
			}
		} else {
			if len(raw) > 1024 || op.Base != base.Root || op.Root != next.Root || len(op.Delta.Changes) != 1 {
				t.Fatalf("expected a single delta, got %d bytes", len(raw))
			}
			ch := op.Delta.Changes[0]
			if string(ch.Label) != "9" || *ch.Before != "bafkqaaa" || *ch.After != target.String() {
				t.Fatal("wrong binding change")
			}
			t.Logf("%s %d bytes", r.URL.Path, len(raw))
		}
		return w.Result(), nil
	})
	c, err := New(Options{BaseURL: "https://gateway.invalid", HTTPClient: &http.Client{Transport: rt}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.MaterializeAuthentication(t.Context(), base); err != nil {
		t.Fatal(err)
	}
	base.State.Entries[0].Label[0] = 'x'
	if _, err := c.MaterializeAuthentication(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	if _, err := c.MaterializeAuthenticationBatch(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	if sent != 3 {
		t.Fatal(sent)
	}
}

func TestListDeltaClearsPayloadAndDeletesSparseTail(t *testing.T) {
	v := cid.MustParse("bafkqaaa")
	entry := engine.Entry{Label: coordinate.EncodeIndex(1 << 61), Target: v}
	d, err := relationDelta(engine.State{PayloadCID: v, Entries: []engine.Entry{entry}}, engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.List}})
	if err != nil || d.PayloadCID == nil || *d.PayloadCID != "" || len(d.Changes) != 1 || d.Changes[0].After != nil || *d.Changes[0].Before != v.String() || !bytes.Equal(entry.Label, d.Changes[0].Label) {
		t.Fatal(d, err)
	}
}
