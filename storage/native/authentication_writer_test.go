package embedded

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"testing"

	maltprofile "github.com/dewebprotocol/malt-client/node/profile"
	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/storage/arctable/lineage"
	kv "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/arcset"
	"github.com/dewebprotocol/malt-core/auth/coordinate"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

func retainedService(t *testing.T, db kv.KVStore, cache uint64) *Service {
	t.Helper()
	s, err := New("retained", db, WithStoreOwnership(false), WithAuthenticationStorage(RebuildAuth), WithRetainedWriterCacheBytes(cache))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func retainedInventory(t *testing.T, db kv.KVStore) map[string][]byte {
	t.Helper()
	it := db.NewIterator(t.Context(), nil, nil)
	defer it.Close()
	out := map[string][]byte{}
	for it.Next() {
		out[string(it.Key())] = bytes.Clone(it.Value())
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRetainedWriterNonemptyLabels(t *testing.T) {
	db := memory.New()
	s := retainedService(t, db, 8<<20)
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}}
	base, err := s.BuildAuthentication(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	target := cid.MustParse("bafkqaaa")
	for _, label := range [][]byte{nil, {}} {
		state.Entries = []engine.Entry{{Label: label, Target: target}}
		if _, err := encodeTypedState(state); err == nil {
			t.Fatal("encoded empty retained label")
		}
		if _, err := s.BuildAuthentication(t.Context(), state); err == nil {
			t.Fatal("built state with empty label")
		}
		if _, err := s.ApplyAuthentication(t.Context(), base, authentication.Delta{Changes: []engine.Change{{Label: label, After: target}}}); err == nil {
			t.Fatal("applied empty label")
		}
	}
	changes := []engine.Change{{Label: []byte{0}, After: target}, {Label: []byte("a/b"), After: target}}
	root, err := s.ApplyAuthentication(t.Context(), base, authentication.Delta{Changes: changes})
	if err != nil {
		t.Fatal(err)
	}
	cold := retainedService(t, db, 0)
	got, err := cold.SnapshotAuthentication(t.Context(), root)
	if err != nil || len(got.Entries) != len(changes) {
		t.Fatalf("cold snapshot: %+v, %v", got, err)
	}
	for _, change := range changes {
		if !slices.ContainsFunc(got.Entries, func(e engine.Entry) bool {
			return bytes.Equal(e.Label, change.Label) && e.Target.Equals(change.After)
		}) {
			t.Fatalf("lost binding for %x", change.Label)
		}
	}
}

func TestRetainedWriterSharesCacheBudgetAndReset(t *testing.T) {
	cache := NewAuthenticationCache(8 << 20)
	db := memory.New()
	s, err := New("shared", db, WithAuthenticationStorage(RebuildAuth), WithAuthenticationCache(cache))
	if err != nil {
		t.Fatal(err)
	}
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, Entries: []engine.Entry{{Label: []byte("file"), Target: cid.MustParse("bafkqaaa")}}}
	root, err := s.BuildAuthentication(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	stats := cache.Stats()
	if stats.Writers.Bytes == 0 || stats.Nodes.Capacity+stats.Preparation.Capacity+stats.Query.Capacity+stats.Writers.Capacity != 8<<20 {
		t.Fatalf("writer omitted from shared budget: %+v", stats)
	}
	cache.Reset()
	if cache.Stats().Writers.Bytes != 0 || s.cachedWriter(root) != nil {
		t.Fatal("reset left a warm writer")
	}
	rewriteLineage(t, s.arcsets.Lineage, root, func(b *lineage.Block) { b.Arcs[typedLabelPath([]byte("file"))] = cid.Undef })
	if _, err := s.SnapshotAuthentication(t.Context(), root); err == nil {
		t.Fatal("cold read bypassed corrupted durable inputs")
	}
	if _, err := New("conflicting", memory.New(), WithAuthenticationCache(cache), WithRetainedWriterCacheBytes(0)); err == nil {
		t.Fatal("shared cache silently ignored explicit writer budget")
	}
	disabled, err := New("disabled", memory.New(), WithAuthenticationStorage(RebuildAuth), WithAuthenticationCacheBytes(0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := disabled.BuildAuthentication(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	if stats := disabled.AuthenticationCacheStats(); stats.Writers.Bytes != 0 || stats.Writers.Capacity != 0 {
		t.Fatalf("zero budget retained writer: %+v", stats)
	}
}

func TestSharedAuthenticationCacheCannotInventRootsInAnotherStore(t *testing.T) {
	first, err := New("same", memory.New(), WithAuthenticationStorage(RebuildAuth))
	if err != nil {
		t.Fatal(err)
	}
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, Entries: []engine.Entry{{Label: []byte("file"), Target: cid.MustParse("bafkqaaa")}}}
	root, err := first.BuildAuthentication(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	query := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: root.String(), Steps: [][]byte{}, Operation: "binding", Label: &state.Entries[0].Label}
	if _, err := first.Authenticate(t.Context(), query); err != nil {
		t.Fatal(err)
	}
	second, err := New("same", memory.New(), WithAuthenticationStorage(RebuildAuth), WithAuthenticationCache(first.authenticationCache), WithCommitmentBackend(maltcid.BackendKindKZG, first.backends[maltcid.BackendKindKZG]))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.SnapshotAuthentication(t.Context(), root); err == nil {
		t.Error("snapshot reused another store's retained Writer")
	}
	if _, err := second.ApplyAuthentication(t.Context(), root, authentication.Delta{}); err == nil {
		t.Error("empty delta accepted an unmaterialized base")
	}
	if _, err := second.Authenticate(t.Context(), query); err == nil {
		t.Error("query cache bypassed store placement")
	}
}

func TestInstalledCandidatesServeFirstReadWithoutColdRebuild(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprint(batch), func(t *testing.T) {
			s := newBatchService(t, memory.New(), RebuildAuth)
			s.authenticationCache = newAuthenticationCache(4<<20, 0, 0)
			var root string
			var label []byte
			if batch {
				fixture := typedBatchFixture(t, s)
				if _, err := s.MaterializeAuthenticationBatchWithPayloads(t.Context(), fixture, s); err != nil {
					t.Fatal(err)
				}
				root, label = fixture.Root, []byte("child")
			} else {
				candidate, err := authentication.Prepare(t.Context(), s.engine, prefixFixture("file", cid.MustParse("bafkqaaa")))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.MaterializeAuthentication(t.Context(), candidate); err != nil {
					t.Fatal(err)
				}
				root, label = candidate.Root, []byte("file")
			}
			phases := new(cachePhaseCollector)
			ctx := observability.WithObserver(t.Context(), phases)
			q := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: root, Steps: [][]byte{}, Operation: "binding", Label: &label}
			result, err := s.Authenticate(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := authentication.Verify(s.engine, q, result); err != nil || !ok {
				t.Fatal("installed proof invalid", err)
			}
			if phases.count(observability.PhaseAuthenticationRecovery) != 0 || phases.count(observability.PhaseAuthenticationRebuild) != 0 {
				t.Fatal("installed candidate cache was bypassed")
			}
		})
	}
}

func TestOverwriteDeltaRejectsCachedObsoleteBase(t *testing.T) {
	s, err := New("overwrite", memory.New(), WithArcTableMode("overwrite"))
	if err != nil {
		t.Fatal(err)
	}
	a := cid.MustParse("bafkqaaa")
	b := cid.MustParse("bafkreigh2akiscaildcw4535x7k5vfhq56bqddhziq3p4mwfmlz4vfu2ta")
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, Entries: []engine.Entry{{Label: []byte("file"), Target: a}}}
	r1, err := s.BuildAuthentication(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := s.ApplyAuthentication(t.Context(), r1, authentication.Delta{Changes: []engine.Change{{Label: []byte("file"), Before: a, After: b}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyAuthentication(t.Context(), r1, authentication.Delta{}); err == nil {
		t.Fatal("empty delta revived an obsolete overwrite Root")
	}
	op := maltprofile.Update{Base: r1, Root: r1, Delta: protocol.AuthenticationDelta{Profile: protocol.AuthenticationDeltaProfile, Changes: []protocol.AuthenticationChange{}}}
	if _, err := s.PrepareUpdates(t.Context(), []maltprofile.Update{op}); !errors.Is(err, maltprofile.ErrRootNotMaterialized) {
		t.Fatalf("expected missing overwrite base, got %v", err)
	}
	if got, err := s.ApplyAuthentication(t.Context(), r2, authentication.Delta{}); err != nil || !got.Equals(r2) {
		t.Fatal("current no-op failed", got, err)
	}
	if _, err := s.SnapshotAuthentication(t.Context(), r2); err != nil {
		t.Fatal(err)
	}
}

func TestRetainedWriterPersistsOnlyDeltaAndSurvivesColdRestart(t *testing.T) {
	db := memory.New()
	s := retainedService(t, db, 8<<20)
	a := cid.MustParse("bafkqaaa")
	b := cid.MustParse("bafkreigh2akiscaildcw4535x7k5vfhq56bqddhziq3p4mwfmlz4vfu2ta")
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, Entries: []engine.Entry{{Label: []byte("@payload"), Target: a}, {Label: []byte("d1"), Target: a}, {Label: []byte("d2"), Target: a}, {Label: []byte("unchanged"), Target: a}}}
	r1, err := s.BuildAuthentication(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	before := retainedInventory(t, db)
	r2, err := s.ApplyAuthentication(t.Context(), r1, authentication.Delta{Changes: []engine.Change{{Label: []byte("d1"), Before: a, After: b}, {Label: []byte("d2"), Before: a, After: b}}})
	if err != nil {
		t.Fatal(err)
	}
	after := retainedInventory(t, db)
	if len(after)-len(before) != 1 {
		t.Fatalf("expected one lineage block; got %d new rows", len(after)-len(before))
	}
	for key, value := range before {
		if !bytes.Equal(after[key], value) {
			t.Fatal("rewrote an old version")
		}
	}
	blockKey := append([]byte("gateway/lineage/"+base64.RawURLEncoding.EncodeToString([]byte(s.scope))+"/"), r2.Bytes()...)
	block, err := lineage.Decode(after[string(blockKey)])
	if err != nil || !block.Parent.Equals(r1) || len(block.Arcs) != 2 {
		t.Fatal("invalid delta block", err)
	}
	for _, name := range []string{"@payload", "unchanged"} {
		if _, ok := block.Arcs[typedLabelPath([]byte(name))]; ok {
			t.Fatalf("unchanged relation copied: %s", name)
		}
	}
	if err := s.CreateReachableSnapshots(t.Context(), r2); err != nil {
		t.Fatal(err)
	}
	if err := s.PreparePublication(t.Context(), r2); err != nil {
		t.Fatal(err)
	}
	snapshot := retainedInventory(t, db)
	if len(snapshot) <= len(after) || !bytes.Equal(snapshot[string(blockKey)], after[string(blockKey)]) {
		t.Fatal("snapshot replaced durable delta/history")
	}
	r3, err := s.ApplyAuthentication(t.Context(), r2, authentication.Delta{Changes: []engine.Change{{Label: []byte("d2"), Before: b}}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := s.arcsets.Lineage.Get(t.Context(), r3.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := lineage.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if target, ok := deleted.Arcs[typedLabelPath([]byte("d2"))]; !ok || target.Defined() {
		t.Fatal("missing deletion tombstone")
	}
	// All checks below rebuild solely from durable original relations.
	s = retainedService(t, db, 0)
	for _, tc := range []struct {
		root   cid.Cid
		label  string
		target cid.Cid
	}{{r1, "d1", a}, {r2, "d1", b}, {r2, "unchanged", a}, {r3, "d2", cid.Undef}} {
		label := []byte(tc.label)
		q := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: tc.root.String(), Steps: [][]byte{}, Operation: "binding", Label: &label}
		result, err := s.Authenticate(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := authentication.Verify(s.engine, q, result); !ok || err != nil || !result.Binding.Target.Equals(tc.target) {
			t.Fatal("cold proof mismatch", err)
		}
	}
	if len(retainedInventory(t, db)) != len(snapshot)+1 {
		t.Fatal("cold reads persisted derived data")
	}
	if s.RetainedWriterCacheStats().Bytes != 0 {
		t.Fatal("disabled cache retained data")
	}
	// Release the valid independent snapshot before testing canonical recovery.
	if err := s.DeleteSnapshot(t.Context(), r2); err != nil {
		t.Fatal(err)
	}
	// Corrupt canonical inputs must fail closed after caches are dropped.
	rewriteLineage(t, s.arcsets.Lineage, r2, func(b *lineage.Block) { b.Arcs[typedLabelPath([]byte("d1"))] = a })
	if _, err := s.SnapshotAuthentication(t.Context(), r2); err == nil {
		t.Fatal("corrupt relation accepted")
	}
}

func TestRetainedPositionalDeltaTruncatesAndPreservesPayload(t *testing.T) {
	db := memory.New()
	s := retainedService(t, db, 8<<20)
	a := cid.MustParse("bafkqaaa")
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.List, DerivationProfile: uint8(derivation.Direct), Profile: maltcid.KZG4096}, PayloadCID: a, Entries: []engine.Entry{{Label: coordinate.EncodeIndex(0), Target: a}, {Label: coordinate.EncodeIndex(1), Target: a}}}
	root, err := s.BuildAuthentication(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	count := uint64(1)
	empty := cid.Undef
	next, err := s.ApplyAuthentication(t.Context(), root, authentication.Delta{Count: &count, PayloadCID: &empty})
	if err != nil {
		t.Fatal(err)
	}
	s = retainedService(t, db, 0)
	got, err := s.SnapshotAuthentication(t.Context(), next)
	if err != nil || len(got.Entries) != 1 || got.PayloadCID.Defined() {
		t.Fatal("cold truncated snapshot", got, err)
	}
	old, err := s.SnapshotAuthentication(t.Context(), root)
	if err != nil || len(old.Entries) != 2 || !old.PayloadCID.Equals(a) {
		t.Fatal("old positional root lost", err)
	}
}

func TestSparseListTruncationSurvivesColdRecovery(t *testing.T) {
	ctx := t.Context()
	db := memory.New()
	s := retainedService(t, db, 8<<20)
	value := cid.MustParse("bafkqaaa")
	state := engine.State{
		Descriptor: maltcid.RootDescriptor{Layout: maltcid.List, DerivationProfile: uint8(derivation.Direct), Profile: maltcid.KZG4096},
		PayloadCID: value,
	}
	const far = uint64(1) << 48
	for _, i := range []uint64{0, 1, 3, far} {
		state.Entries = append(state.Entries, engine.Entry{Label: coordinate.EncodeIndex(i), Target: value})
	}
	base, err := s.BuildAuthentication(ctx, state)
	if err != nil {
		t.Fatal(err)
	}
	cutoff := uint64(1)
	next, err := s.ApplyAuthentication(ctx, base, authentication.Delta{Count: &cutoff})
	if err != nil {
		t.Fatal(err)
	}
	s = retainedService(t, db, 0)
	for _, root := range []cid.Cid{base, next} {
		got, err := s.SnapshotAuthentication(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		want := state.Entries
		if root.Equals(next) {
			want = want[:1]
		}
		if !got.PayloadCID.Equals(value) || len(got.Entries) != len(want) {
			t.Fatalf("unexpected recovered state for %s: %+v", root, got)
		}
		slices.SortFunc(got.Entries, func(a, b engine.Entry) int { return bytes.Compare(a.Label, b.Label) })
		for i, entry := range got.Entries {
			if !bytes.Equal(entry.Label, want[i].Label) || !entry.Target.Equals(want[i].Target) {
				t.Fatalf("unexpected recovered binding for %s: %+v", root, entry)
			}
		}
	}
	raw, err := s.arcsets.Lineage.Get(ctx, next.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	block, err := lineage.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(block.Arcs) != 3 {
		t.Fatalf("expected three occupied suffix labels, got %d", len(block.Arcs))
	}
	for _, i := range []uint64{1, 3, far} {
		got, ok := block.Arcs[typedLabelPath(coordinate.EncodeIndex(i))]
		if !ok || got.Defined() {
			t.Fatalf("missing deletion at index %d", i)
		}
	}
}

type failingRetainedStore struct {
	kv.KVStore
	fail bool
}
type failingRetainedBatch struct {
	kv.Batch
	owner *failingRetainedStore
}

func (s *failingRetainedStore) Batch() kv.Batch { return &failingRetainedBatch{s.KVStore.Batch(), s} }
func (b *failingRetainedBatch) Commit(ctx context.Context) error {
	if b.owner.fail {
		b.Batch.Cancel()
		return errors.New("injected commit failure")
	}
	return b.Batch.Commit(ctx)
}

func TestFailedRetainedCommitDoesNotSeedCache(t *testing.T) {
	db := &failingRetainedStore{KVStore: memory.New()}
	s := retainedService(t, db, 8<<20)
	a := cid.MustParse("bafkqaaa")
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}}
	root, err := s.BuildAuthentication(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	delta := authentication.Delta{Changes: []engine.Change{{Label: []byte("a"), After: a}}}
	base, err := s.authenticationWriter(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := base.Apply(t.Context(), delta)
	if err != nil {
		t.Fatal(err)
	}
	db.fail = true
	if _, err := s.ApplyAuthentication(t.Context(), root, delta); err == nil {
		t.Fatal("failure lost")
	}
	if s.cachedWriter(candidate.Root()) != nil {
		t.Fatal("failed commit entered cache")
	}
	if _, err := s.SnapshotAuthentication(t.Context(), candidate.Root()); err == nil {
		t.Fatal("failed root visible")
	}
	db.fail = false
	if _, err := s.ApplyAuthentication(t.Context(), root, delta); err != nil {
		t.Fatal(err)
	}
	// Direct immutable lineage also preserves branching and A -> B -> A.
	back, err := s.ApplyAuthentication(t.Context(), candidate.Root(), authentication.Delta{Changes: []engine.Change{{Label: []byte("a"), Before: a}}})
	if err != nil || !back.Equals(root) {
		t.Fatal("checkout", err)
	}
	if _, err := s.table.Get(t.Context(), s.typedNamespace(), candidate.Root(), arcset.Path(typedMetadata)); err != nil {
		t.Fatal(err)
	}
}

func rewriteLineage(t *testing.T, db kv.KVStore, root cid.Cid, edit func(*lineage.Block)) {
	t.Helper()
	key := root.Bytes()
	raw, err := db.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	block, err := lineage.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	edit(&block)
	raw, err = block.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put(t.Context(), key, raw); err != nil {
		t.Fatal(err)
	}
}
