package embedded

import (
	"errors"
	"fmt"
	"github.com/dewebprotocol/malt-client/storage/arctable/keyspace"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"testing"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/observed"
	"github.com/dewebprotocol/malt-client/storage/kv/badger"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

func TestMaterializedHeadReplacesCompleteViewsAndRecoversHistory(t *testing.T) {
	store, err := badger.New(badger.WithInMemory(true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s := newBatchService(t, store, RebuildAuth)
	var previous cid.Cid
	var roots []cid.Cid
	for i := 0; i < 4; i++ {
		state := prefixFixture("changing", embeddedTestCID(t, fmt.Sprint(i)))
		for label := 0; label < 100; label++ {
			state.Entries = append(state.Entries, engine.Entry{Label: []byte(fmt.Sprintf("fixed-%d", label)), Target: cid.MustParse("bafkqaaa")})
		}
		candidate, err := authentication.Prepare(t.Context(), s.engine, state)
		if err != nil {
			t.Fatal(err)
		}
		if previous.Defined() {
			candidate.Previous = previous.String()
		}
		if _, err := s.MaterializeAuthentication(t.Context(), candidate); err != nil {
			t.Fatal(err)
		}
		root := cid.MustParse(candidate.Root)
		if err := s.PreparePublication(t.Context(), root); err != nil {
			t.Fatal(err)
		}
		if err := s.MaterializeHead(t.Context(), "main", uint64(i+1), root); err != nil {
			t.Fatal(err)
		}
		if previous.Defined() {
			if _, err := store.Get(t.Context(), keyspace.CompleteViewKey(s.typedNamespace(), previous)); !errors.Is(err, kvstore.ErrNotFound) {
				t.Fatalf("old HEAD retained a complete view: %v", err)
			}
			parent, err := s.table.(arctable.LineageReader).GetParent(t.Context(), s.typedNamespace(), root)
			if err != nil || !parent.Equals(previous) {
				t.Fatalf("lost canonical parent: %s, %v", parent, err)
			}
		}
		previous = root
		roots = append(roots, root)
	}
	reopened := newBatchService(t, store, RebuildAuth)
	for _, root := range roots {
		candidate, err := reopened.AuthenticationCandidate(t.Context(), root)
		if err != nil {
			t.Fatal(err)
		}
		if err := authentication.ValidateCandidate(t.Context(), reopened.engine, candidate); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRelationProofMismatchRejectedWithInstalledState(t *testing.T) {
	s := newBatchService(t, memory.New(), RebuildAuth)
	root, err := s.BuildAuthentication(t.Context(), prefixFixture("name", cid.MustParse("bafkqaaa")))
	if err != nil {
		t.Fatal(err)
	}
	if s.cachedWriter(root) == nil {
		t.Fatal("successful installation did not retain active state")
	}
	arcs, err := encodeTypedState(prefixFixture("name", embeddedTestCID(t, "wrong")))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.table.(arctable.SnapshotArcTable).CreateSnapshot(t.Context(), s.typedNamespace(), root, arcs); err != nil {
		t.Fatal(err)
	}
	q := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: root.String(), Steps: [][]byte{[]byte("name")}, Operation: "resolve"}
	if _, err := s.Authenticate(t.Context(), q); err == nil {
		t.Fatal("relation mismatch returned an authentication result")
	}
	if s.authenticationCache.Stats().Query.Entries != 0 {
		t.Fatal("failed relation was cached")
	}
}

func TestRelationPhaseDoesNotRedefineMaterializationArcTableTiming(t *testing.T) {
	s := newBatchService(t, memory.New(), PersistAuth)
	s.table = observed.New(s.table, s.metrics)
	root, err := s.BuildAuthentication(t.Context(), prefixFixture("name", cid.MustParse("bafkqaaa")))
	if err != nil {
		t.Fatal(err)
	}
	label := []byte("name")
	q := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: root.String(), Operation: "binding", Label: &label}
	collector := new(cachePhaseCollector)
	if _, err := s.Authenticate(observability.WithObserver(t.Context(), collector), q); err != nil {
		t.Fatal(err)
	}
	if collector.count(observability.PhaseRelationLookup) == 0 {
		t.Fatal("missing original-label relation observability")
	}
	if collector.count(observability.PhaseArcTableLookup) != 0 {
		t.Fatal("relation lookup inflated nested materialization ArcTable timing")
	}
}

func TestMaterializedHeadPreservesWideAndSharedGraphBudgets(t *testing.T) {
	for _, shape := range []struct {
		name             string
		children, labels int
		budget           uint64
	}{
		{"wide", 1, 100, 1000},
		{"many-small", 4, 1, 128},
	} {
		t.Run(shape.name, func(t *testing.T) {
			store, err := badger.New(badger.WithInMemory(true))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			s := newBatchService(t, store, RebuildAuth)
			previous := make([]cid.Cid, shape.children)
			var head cid.Cid
			for version := 0; version < 12; version++ {
				parent := prefixFixture("unused", cid.MustParse("bafkqaaa"))
				parent.Entries = nil
				for child := range previous {
					state := prefixFixture("unused", cid.MustParse("bafkqaaa"))
					state.Entries = nil
					for label := 0; label < shape.labels; label++ {
						state.Entries = append(state.Entries, engine.Entry{Label: []byte(fmt.Sprintf("%d-%d", child, label)), Target: embeddedTestCID(t, fmt.Sprint(version))})
					}
					candidate, err := authentication.Prepare(t.Context(), s.engine, state)
					if err != nil {
						t.Fatal(err)
					}
					if previous[child].Defined() {
						candidate.Previous = previous[child].String()
					}
					if _, err := s.MaterializeAuthentication(t.Context(), candidate); err != nil {
						t.Fatal(err)
					}
					previous[child] = cid.MustParse(candidate.Root)
					parent.Entries = append(parent.Entries, engine.Entry{Label: []byte(fmt.Sprint(child)), Target: previous[child]})
				}
				candidate, err := authentication.Prepare(t.Context(), s.engine, parent)
				if err != nil {
					t.Fatal(err)
				}
				if head.Defined() {
					candidate.Previous = head.String()
				}
				if _, err := s.MaterializeAuthentication(t.Context(), candidate); err != nil {
					t.Fatal(err)
				}
				head = cid.MustParse(candidate.Root)
				if err := s.MaterializeHead(t.Context(), "main", uint64(version+1), head); err != nil {
					t.Fatalf("version %d: %v", version, err)
				}
			}
			reopened := newBatchService(t, store, RebuildAuth)
			if _, err := reopened.reachableViewsWithBudget(t.Context(), head, newMaterializationTraversalBudget(shape.budget)); err != nil {
				t.Fatal("restart", err)
			}
		})
	}
}
