package embedded

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/storage/arctable/keyspace"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

func TestEmbeddedHeadTraversalBudget(t *testing.T) {
	if _, err := New("budget", memory.New(), WithHeadMaterializationWork(0)); err == nil {
		t.Fatal("zero materialization budget accepted")
	}
	s, err := New("budget", memory.New(), WithHeadMaterializationWork(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	state := prefixFixture("file", embeddedTestCID(t, "body"))
	state.Descriptor.Profile = maltcid.KZG4096
	root, err := s.BuildAuthentication(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PreparePublication(t.Context(), root); err != nil {
		t.Fatalf("head-specific budget changed publication: %v", err)
	}
	if err := s.MaterializeHead(t.Context(), "main", 1, root); err == nil || !strings.Contains(err.Error(), "traversal work exceeds limit 1") {
		t.Fatalf("over-budget head error = %v", err)
	}
}

func TestPublicationOnlyValidatesAndHeadOwnsReachableCompleteViews(t *testing.T) {
	for _, mode := range []string{PersistAuth, RebuildAuth} {
		t.Run(mode, func(t *testing.T) {
			store := &publicationWriteCounter{KVStore: memory.New()}
			s := newBatchService(t, store, mode)
			value := embeddedTestCID(t, "unchanged")
			child, err := s.BuildAuthentication(t.Context(), prefixFixture("kept", value))
			if err != nil {
				t.Fatal(err)
			}
			parentState := prefixFixture("left", child)
			parentState.Entries = append(parentState.Entries, engine.Entry{Label: []byte("right"), Target: child})
			parent, err := s.BuildAuthentication(t.Context(), parentState)
			if err != nil {
				t.Fatal(err)
			}
			commits := store.commits
			if err := s.PreparePublication(t.Context(), parent); err != nil {
				t.Fatal(err)
			}
			if store.commits != commits {
				t.Fatal("publication created a snapshot")
			}
			if err := s.MaterializeHead(t.Context(), "main", 1, parent); err != nil {
				t.Fatal(err)
			}
			for _, root := range []cid.Cid{parent, child} {
				if _, err := store.Get(t.Context(), keyspace.CompleteViewKey(s.typedNamespace(), root)); err != nil {
					t.Fatal("missing reachable head view", err)
				}
			}
			commits = store.commits
			if err := s.MaterializeHead(t.Context(), "main", 1, parent); err != nil {
				t.Fatal(err)
			}
			if store.commits != commits {
				t.Fatal("retry rewrote a materialized head")
			}
			// A fork holds the shared child alive while main moves to an unrelated graph.
			if err := s.MaterializeHead(t.Context(), "fork", 1, child); err != nil {
				t.Fatal(err)
			}
			next, err := s.BuildAuthentication(t.Context(), prefixFixture("other", value))
			if err != nil {
				t.Fatal(err)
			}
			if err := s.MaterializeHead(t.Context(), "main", 2, next); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Get(t.Context(), keyspace.CompleteViewKey(s.typedNamespace(), parent)); !errors.Is(err, kvstore.ErrNotFound) {
				t.Fatal("old parent retained", err)
			}
			if _, err := store.Get(t.Context(), keyspace.CompleteViewKey(s.typedNamespace(), child)); err != nil {
				t.Fatal("fork lost shared child", err)
			}
			if err := s.CreateSnapshot(t.Context(), child); err != nil {
				t.Fatal(err)
			}
			if err := s.ReleaseHead(t.Context(), "fork", 2); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Get(t.Context(), keyspace.CompleteViewKey(s.typedNamespace(), child)); err != nil {
				t.Fatal("explicit snapshot lost", err)
			}
			if err := s.DeleteSnapshot(t.Context(), child); err != nil {
				t.Fatal(err)
			}
			reopened := newBatchService(t, store, mode)
			for _, root := range []cid.Cid{parent, child, next} {
				candidate, err := reopened.AuthenticationCandidate(t.Context(), root)
				if err != nil {
					t.Fatal(err)
				}
				if err := authentication.ValidateCandidate(t.Context(), s.engine, candidate); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestFailedMaterializedHeadReplacementRetainsPreviousView(t *testing.T) {
	store := &failingRetainedStore{KVStore: memory.New()}
	s := newBatchService(t, store, RebuildAuth)
	before := embeddedTestCID(t, "before")
	root, err := s.BuildAuthentication(t.Context(), prefixFixture("label", before))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MaterializeHead(t.Context(), "main", 1, root); err != nil {
		t.Fatal(err)
	}
	next, err := s.ApplyAuthentication(t.Context(), root, authentication.Delta{Changes: []engine.Change{{Label: []byte("label"), Before: before, After: embeddedTestCID(t, "after")}}})
	if err != nil {
		t.Fatal(err)
	}
	store.fail = true
	if err := s.PreparePublication(t.Context(), next); err != nil {
		t.Fatal("validation unexpectedly writes", err)
	}
	if err := s.MaterializeHead(t.Context(), "main", 2, next); err == nil {
		t.Fatal("failed head replacement succeeded")
	}
	if _, err := store.Get(t.Context(), keyspace.CompleteViewKey(s.typedNamespace(), root)); err != nil {
		t.Fatal("old head lost after failure", err)
	}
	if _, err := store.Get(t.Context(), keyspace.CompleteViewKey(s.typedNamespace(), next)); !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatal("partial replacement visible", err)
	}
}

type publicationWriteCounter struct {
	kvstore.KVStore
	commits int
}

func (s *publicationWriteCounter) Batch() kvstore.Batch {
	return &publicationCountedBatch{Batch: s.KVStore.Batch(), owner: s}
}

type publicationCountedBatch struct {
	kvstore.Batch
	owner *publicationWriteCounter
}

func (b *publicationCountedBatch) Commit(ctx context.Context) error {
	if err := b.Batch.Commit(ctx); err != nil {
		return err
	}
	b.owner.commits++
	return nil
}
