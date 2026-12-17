// Package httpapi shares Bucket wire operations between node hosts.
// Callers must bind the authorized storage capabilities before dispatch.
package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"

	maltprofile "github.com/dewebprotocol/malt-client/node/profile"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	cid "github.com/ipfs/go-cid"
)

// Updates replays a wire delta using the selected scope. Hosts supply their
// own delivery policy for errors from storage and authorization.
type Updates struct {
	Planner maltprofile.UpdatePlanner
	Failure func(http.ResponseWriter, error)
}

// HTTP carries only the root pair and the Core delta. The batch delta groups
// ordered root pairs under one retry identity. Check exact keys and duplicates
// here; Core owns the nested authentication-delta decoder.
func updateFields(raw []byte, names ...string) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return nil, errors.New("expected update object")
	}
	fields := make(map[string]json.RawMessage, len(names))
	for _, name := range names {
		fields[name] = nil
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, err
		}
		name, ok := key.(string)
		if old, exists := fields[name]; !ok || !exists || old != nil {
			return nil, fmt.Errorf("unexpected or duplicate update field %q", name)
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, err
		}
		if bytes.Equal(value, []byte("null")) {
			return nil, fmt.Errorf("null update field %q", name)
		}
		fields[name] = value
	}
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("trailing update data")
	}
	for _, name := range names {
		if fields[name] == nil {
			return nil, fmt.Errorf("missing update field %q", name)
		}
	}
	return fields, nil
}

func parseRootPair(raw []byte, allowCreate bool) (maltprofile.Update, json.RawMessage, error) {
	var u maltprofile.Update
	f, err := updateFields(raw, "r0", "r1", "delta")
	if err != nil {
		return u, nil, err
	}
	for _, key := range []string{"r0", "r1"} {
		var text string
		if err := json.Unmarshal(f[key], &text); err != nil {
			return u, nil, err
		}
		if key == "r0" && text == "" && allowCreate {
			continue
		}
		root, err := cid.Decode(text)
		if err != nil || root.String() != text {
			return u, nil, fmt.Errorf("noncanonical %s", key)
		}
		if _, _, err := maltcid.ParseRoot(root); err != nil {
			return u, nil, err
		}
		if key == "r0" {
			u.Base = root
		} else {
			u.Root = root
		}
	}
	return u, f["delta"], nil
}

func parseUpdate(raw []byte) (maltprofile.Update, error) {
	u, d, err := parseRootPair(raw, true)
	if err == nil {
		u.Delta, err = protocol.DecodeAuthenticationDelta(d)
	}
	return u, err
}

func parseUpdateBatch(raw []byte) (protocol.AuthenticationBatch, []maltprofile.Update, string, error) {
	var b protocol.AuthenticationBatch
	pair, d, err := parseRootPair(raw, false)
	if err != nil {
		return b, nil, "", err
	}
	fields, err := updateFields(d, "transaction_id", "digest", "updates")
	if err != nil {
		return b, nil, "", err
	}
	var digest string
	if err := json.Unmarshal(fields["digest"], &digest); err != nil || len(digest) != 64 {
		return b, nil, "", errors.New("invalid expected batch digest")
	}
	b.Profile = protocol.AuthenticationBatchProfile
	b.Base, b.Root = pair.Base.String(), pair.Root.String()
	if err := json.Unmarshal(fields["transaction_id"], &b.TransactionID); err != nil {
		return b, nil, "", err
	}
	decoder := json.NewDecoder(bytes.NewReader(fields["updates"]))
	if t, err := decoder.Token(); err != nil || t != json.Delim('[') {
		return b, nil, "", errors.New("expected updates array")
	}
	var updates []maltprofile.Update
	// Let Core reject invalid order, duplicate Roots and transaction IDs before
	// doing any tree work. The complete dependency graph is checked after replay.
	for decoder.More() {
		if len(updates) >= protocol.MaxAuthenticationBatchObjects {
			return b, nil, "", errors.New("too many updates")
		}
		var item json.RawMessage
		if err := decoder.Decode(&item); err != nil {
			return b, nil, "", err
		}
		u, err := parseUpdate(item)
		if err != nil {
			return b, nil, "", err
		}
		desc, _, _ := maltcid.ParseRoot(u.Root)
		c := protocol.AuthenticationCandidate{Profile: protocol.AuthenticationProfile, Root: u.Root.String()}
		c.State.Descriptor = desc
		if u.Base.Defined() {
			c.Previous = u.Base.String()
		}
		b.Candidates = append(b.Candidates, c)
		updates = append(updates, u)
	}
	if err := b.Validate(); err != nil {
		return b, nil, "", err
	}
	b.Candidates = nil
	return b, updates, digest, nil
}

func (s Updates) Submit(w http.ResponseWriter, r *http.Request, single nodeapi.AuthenticationWriter, batches nodeapi.AuthenticationBatch) {
	w.Header().Set("Cache-Control", "no-store")
	SetAuthenticationHeaders(w.Header())
	if s.Planner == nil || single == nil && batches == nil {
		writeError(w, http.StatusServiceUnavailable, "authentication updates unavailable")
		return
	}
	raw, ok := AuthenticationBody(w, r)
	if !ok {
		return
	}
	var b protocol.AuthenticationBatch
	var updates []maltprofile.Update
	var expectedDigest string
	var err error
	if single != nil {
		updates = make([]maltprofile.Update, 1)
		updates[0], err = parseUpdate(raw)
	} else {
		b, updates, expectedDigest, err = parseUpdateBatch(raw)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	candidates, err := s.Planner.PrepareUpdates(r.Context(), updates)
	if err != nil {
		s.Failure(w, err)
		return
	}
	if len(candidates) != len(updates) {
		s.Failure(w, errors.New("missing reconstructed candidate"))
		return
	}
	for i, c := range candidates {
		if c.Root != updates[i].Root.String() {
			s.Failure(w, errors.New("reconstructed Root mismatch"))
			return
		}
	}
	if single != nil {
		root, err := single.MaterializeAuthentication(r.Context(), candidates[0])
		if err != nil {
			s.Failure(w, err)
			return
		}
		if !root.Equals(updates[0].Root) {
			s.Failure(w, errors.New("materialized Root mismatch"))
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"profile": protocol.AuthenticationProfile, "root": root.String()})
		return
	}
	b.Candidates = candidates
	// Core receipts bind the exact ordered export, even when two different
	// exports represent the same Root. Check before committing the transaction.
	digest, err := b.Digest()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if digest != expectedDigest {
		writeError(w, http.StatusConflict, "reconstructed batch digest mismatch")
		return
	}
	receipt, err := batches.MaterializeAuthenticationBatch(r.Context(), b)
	if err != nil {
		s.Failure(w, err)
		return
	}
	if err := receipt.Validate(b); err != nil {
		s.Failure(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

func (s Updates) BucketBase(w http.ResponseWriter, r *http.Request, source nodeapi.AuthenticationSnapshot) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["base"]) > 1 {
		writeError(w, http.StatusBadRequest, "invalid update base query")
		return
	}
	var base cid.Cid
	if query.Has("base") {
		base, err = cid.Decode(query.Get("base"))
		if err != nil || base.String() != query.Get("base") || !maltcid.IsMaltCid(base) {
			writeError(w, http.StatusBadRequest, "invalid update base Root")
			return
		}
	}
	s.Base(w, r, source, base)
}

// Both snapshots come from the same authorized source. A missing or incompatible
// base selects a cold start. Clients must still recompute and check the Root.
func (s Updates) Base(w http.ResponseWriter, r *http.Request, source nodeapi.AuthenticationSnapshot, base cid.Cid) {
	w.Header().Set("Cache-Control", "no-store")
	if source == nil {
		writeError(w, http.StatusServiceUnavailable, "root manager unavailable")
		return
	}
	root, err := cid.Decode(r.PathValue("root"))
	if err != nil || !maltcid.IsMaltCid(root) {
		writeError(w, http.StatusBadRequest, "invalid update base")
		return
	}
	state, err := source.SnapshotAuthentication(r.Context(), root)
	if err != nil {
		s.Failure(w, err)
		return
	}
	if base.Defined() {
		desc, _, _ := maltcid.ParseRoot(base)
		if desc.Layout != maltcid.Map || desc != state.Descriptor {
			base = cid.Undef
		}
	}
	if base.Defined() && base.Equals(root) {
		writeJSON(w, http.StatusOK, map[string]any{"r0": base.String(), "r1": root.String(), "delta": protocol.AuthenticationDelta{
			Profile: protocol.AuthenticationDeltaProfile, Changes: []protocol.AuthenticationChange{},
		}})
		return
	}
	if base.Defined() {
		previous, err := source.SnapshotAuthentication(r.Context(), base)
		if err != nil && !errors.Is(err, maltprofile.ErrRootNotMaterialized) {
			s.Failure(w, err)
			return
		}
		if err == nil {
			if delta, ok := mapUpdateDelta(previous, state); ok {
				writeJSON(w, http.StatusOK, map[string]any{"r0": base.String(), "r1": root.String(), "delta": delta})
				return
			}
		}
	}
	d := protocol.AuthenticationDelta{Profile: protocol.AuthenticationDeltaProfile, Changes: make([]protocol.AuthenticationChange, len(state.Entries))}
	for i, entry := range state.Entries {
		value := entry.Target.String()
		d.Changes[i] = protocol.AuthenticationChange{Label: entry.Label, After: &value}
	}
	if state.PayloadCID.Defined() {
		value := state.PayloadCID.String()
		d.PayloadCID = &value
	}
	writeJSON(w, http.StatusOK, map[string]any{"r0": "", "r1": root.String(), "delta": d})
}

// Comparing verified input sets also works across branches and snapshots
// without a common physical parent. Labels are arbitrary nonempty bytes.
func mapUpdateDelta(before, after engine.State) (protocol.AuthenticationDelta, bool) {
	// A deletion-heavy delta can exceed the writer's entire input budget.
	// Prefer the cold response whenever it has fewer entries.
	limit := min(len(after.Entries), protocol.MaxAuthenticationChanges)
	if len(before.Entries)-len(after.Entries) > limit {
		return protocol.AuthenticationDelta{}, false
	}
	remaining := make(map[string]cid.Cid, len(before.Entries))
	for _, entry := range before.Entries {
		remaining[string(entry.Label)] = entry.Target
	}
	changes := []protocol.AuthenticationChange{}
	for _, entry := range after.Entries {
		old := remaining[string(entry.Label)]
		delete(remaining, string(entry.Label))
		if old.Equals(entry.Target) {
			continue
		}
		next := entry.Target.String()
		change := protocol.AuthenticationChange{Label: entry.Label, After: &next}
		if old.Defined() {
			prior := old.String()
			change.Before = &prior
		}
		changes = append(changes, change)
	}
	if len(changes)+len(remaining) > limit {
		return protocol.AuthenticationDelta{}, false
	}
	for label, target := range remaining {
		prior := target.String()
		changes = append(changes, protocol.AuthenticationChange{Label: []byte(label), Before: &prior})
	}
	slices.SortFunc(changes, func(a, b protocol.AuthenticationChange) int {
		return bytes.Compare(a.Label, b.Label)
	})
	return protocol.AuthenticationDelta{Profile: protocol.AuthenticationDeltaProfile, Changes: changes}, true
}
