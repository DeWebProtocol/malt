package embedded

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/dewebprotocol/malt-client/node/observability"
	maltprofile "github.com/dewebprotocol/malt-client/node/profile"
	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-client/storage/arctable/observed"
	kvstore "github.com/dewebprotocol/malt-client/storage/kv"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/auth/commitment/ipa"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

func newBatchService(t *testing.T, store kvstore.KVStore, storage string) *Service {
	t.Helper()
	scheme, err := ipa.NewCommitterScheme(ipa.ProfileDirect)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New("batch", store, WithStoreOwnership(false), WithAuthenticationStorage(storage), WithCommitmentBackend(maltcid.BackendKindIPA, scheme))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func typedBatchFixture(t *testing.T, s *Service) protocol.AuthenticationBatch {
	t.Helper()
	e := s.engine
	d := maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.IPA256}
	base, err := authentication.Prepare(t.Context(), e, engine.State{Descriptor: d})
	if err != nil {
		t.Fatal(err)
	}
	child, err := authentication.Prepare(t.Context(), e, engine.State{Descriptor: d, Entries: []engine.Entry{{Label: []byte("@payload"), Target: cid.MustParse("bafkqaaa")}}})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := authentication.PrepareUpdate(t.Context(), e, base, engine.State{Descriptor: d, Entries: []engine.Entry{{Label: []byte("child"), Target: cid.MustParse(child.Root)}}})
	if err != nil {
		t.Fatal(err)
	}
	return protocol.AuthenticationBatch{Profile: protocol.AuthenticationBatchProfile, TransactionID: "batch-1", Base: base.Root, Root: parent.Root, Candidates: []protocol.AuthenticationCandidate{base, child, parent}}
}

func TestAuthenticationBatchAtomicallyPersistsExactReceiptAndRetries(t *testing.T) {
	for _, storage := range []string{PersistAuth, RebuildAuth} {
		t.Run(storage, func(t *testing.T) {
			store := memory.New()
			s := newBatchService(t, store, storage)
			batch := typedBatchFixture(t, s)
			receipt, err := s.MaterializeAuthenticationBatchWithPayloads(t.Context(), batch, s)
			if err != nil {
				t.Fatal(err)
			}
			if err := receipt.Validate(batch); err != nil {
				t.Fatal(err)
			}
			reopened := newBatchService(t, store, storage)
			for _, expected := range batch.Candidates {
				got, err := reopened.AuthenticationCandidate(t.Context(), cid.MustParse(expected.Root))
				if err != nil {
					t.Fatal(err)
				}
				if err := authentication.ValidateCandidate(t.Context(), s.engine, got); err != nil {
					t.Fatal(err)
				}
			}
			again, err := reopened.MaterializeAuthenticationBatchWithPayloads(t.Context(), batch, reopened)
			if err != nil || again != receipt {
				t.Fatalf("retry: %+v %v", again, err)
			}
			changed := batch
			changed.Candidates = batch.Candidates[1:]
			if _, err := reopened.MaterializeAuthenticationBatchWithPayloads(t.Context(), changed, reopened); err == nil {
				t.Fatal("transaction identity reused for different batch")
			}
		})
	}
}

func TestManagedSingleAndBuiltRootUseTheSameLineageRecord(t *testing.T) {
	for _, mode := range []string{PersistAuth, RebuildAuth} {
		t.Run(mode, func(t *testing.T) {
			s := newBatchService(t, memory.New(), mode)
			candidate := typedBatchFixture(t, s).Candidates[1]
			denied := errors.New("quota exceeded")
			var measured map[string]uint64
			ctx := backend.WithRecordReservation(t.Context(), func(_ context.Context, records map[string]uint64) error {
				measured = records
				return denied
			})
			if _, err := s.MaterializeAuthentication(ctx, candidate); !errors.Is(err, denied) {
				t.Fatalf("expected rejection: %v", err)
			}
			key := cid.MustParse(candidate.Root).Bytes()
			if ok, err := s.arcsets.Lineage.Has(ctx, key); err != nil || ok {
				t.Fatalf("rejected root became visible: %v", err)
			}
			calls := 0
			ctx = backend.WithRecordReservation(t.Context(), func(_ context.Context, records map[string]uint64) error {
				calls++
				if !maps.Equal(records, measured) {
					t.Fatal("different charge for same root")
				}
				return nil
			})
			if _, err := s.MaterializeAuthentication(ctx, candidate); err != nil {
				t.Fatal(err)
			}
			if _, err := s.BuildAuthentication(ctx, candidate.State); err != nil {
				t.Fatal(err)
			}
			raw, err := s.arcsets.Lineage.Get(ctx, key)
			if err != nil || calls != 2 || len(measured) != 1 || measured[string(key)] != uint64(len(key)+len(raw)) {
				t.Fatalf("calls=%d records=%v err=%v", calls, measured, err)
			}
		})
	}
}

func TestBatchMetersOnlyDurableLineageAndReceipt(t *testing.T) {
	for _, mode := range []string{PersistAuth, RebuildAuth} {
		t.Run(mode, func(t *testing.T) {
			store := memory.New()
			s := newBatchService(t, store, mode)
			batch := typedBatchFixture(t, s)
			denied := errors.New("quota exceeded")
			var measured map[string]uint64
			ctx := backend.WithRecordReservation(t.Context(), func(_ context.Context, records map[string]uint64) error {
				measured = records
				return denied
			})
			if _, err := s.MaterializeAuthenticationBatchWithPayloads(ctx, batch, s); !errors.Is(err, denied) {
				t.Fatalf("expected precommit rejection: %v", err)
			}
			if len(measured) != len(batch.Candidates)+1 {
				t.Fatalf("unexpected record count %d", len(measured))
			}
			for key := range measured {
				if ok, err := s.arcsets.Lineage.Has(ctx, []byte(key)); err != nil || ok {
					t.Fatalf("rejected record became visible: %v", err)
				}
			}
			calls := 0
			ctx = backend.WithRecordReservation(t.Context(), func(_ context.Context, records map[string]uint64) error {
				calls++
				if !maps.Equal(records, measured) {
					t.Fatal("quota records changed on retry")
				}
				return nil
			})
			for range 2 {
				if _, err := s.MaterializeAuthenticationBatchWithPayloads(ctx, batch, s); err != nil {
					t.Fatal(err)
				}
			}
			if calls != 2 {
				t.Fatalf("reservation calls = %d", calls)
			}
			keys := [][]byte{authenticationTransactionKey(batch.TransactionID)}
			for _, c := range batch.Candidates {
				keys = append(keys, cid.MustParse(c.Root).Bytes())
			}
			for _, key := range keys {
				raw, err := s.arcsets.Lineage.Get(ctx, key)
				if err != nil || measured[string(key)] != uint64(len(key)+len(raw)) {
					t.Fatalf("incorrect durable size for %x: %v", key, err)
				}
			}
		})
	}
}

func TestAuthenticationBatchFailureLeavesNoCandidateOrReceipt(t *testing.T) {
	store := &failAuthenticationCommit{KVStore: memory.New()}
	s := newBatchService(t, store, PersistAuth)
	batch := typedBatchFixture(t, s)
	store.fail = true
	if _, err := s.MaterializeAuthenticationBatchWithPayloads(t.Context(), batch, s); !errors.Is(err, errAuthenticationCommit) {
		t.Fatalf("commit failure: %v", err)
	}
	for _, c := range batch.Candidates {
		if s.authenticationCache.get(s.authenticationCacheKey(cid.MustParse(c.Root))) != nil {
			t.Fatal("failed atomic batch leaked active authentication state")
		}
		if _, err := s.typedSnapshot(t.Context(), cid.MustParse(c.Root), nil); !errors.Is(err, errNoTypedState) {
			t.Fatalf("partial candidate persisted: %v", err)
		}
	}
	if _, err := s.arcsets.Lineage.Get(t.Context(), authenticationTransactionKey(batch.TransactionID)); !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatal("receipt persisted on failure", err)
	}
	store.fail = false
	if _, err := s.MaterializeAuthenticationBatchWithPayloads(t.Context(), batch, s); err != nil {
		t.Fatal("retry after failed atomic commit", err)
	}
}

func TestAuthenticationBatchRejectsTamperedStateBeforeWrites(t *testing.T) {
	store := memory.New()
	s := newBatchService(t, store, PersistAuth)
	batch := typedBatchFixture(t, s)
	batch.Candidates[1].State.Entries[0].Target = cid.MustParse(batch.Base)
	if _, err := s.MaterializeAuthenticationBatchWithPayloads(t.Context(), batch, s); err == nil {
		t.Fatal("tampered state accepted")
	}
	it := store.NewIterator(t.Context(), nil, nil)
	defer it.Close()
	if it.Next() || it.Err() != nil {
		t.Fatal("invalid candidate wrote durable state", it.Err())
	}
}

func TestAuthenticationBatchRequiresMetadataPayloadBeforeWrites(t *testing.T) {
	s := newBatchService(t, memory.New(), PersistAuth)
	body := []byte(`{"application":"heterogeneous-array"}`)
	payload, err := cid.MustParse("bafkreigh2akiscaildcowf2r7lizabvge6xnpb5zvd7cpa75jo3u5e3s4i").Prefix().Sum(body)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := maltcid.RootDescriptor{Layout: maltcid.List, DerivationProfile: uint8(derivation.Direct), Profile: maltcid.IPA256}
	base, err := authentication.Prepare(t.Context(), s.engine, engine.State{Descriptor: descriptor})
	if err != nil {
		t.Fatal(err)
	}
	root, err := authentication.PrepareUpdate(t.Context(), s.engine, base, engine.State{Descriptor: descriptor, PayloadCID: payload})
	if err != nil {
		t.Fatal(err)
	}
	batch := protocol.AuthenticationBatch{Profile: protocol.AuthenticationBatchProfile, TransactionID: "metadata",
		Base: base.Root, Root: root.Root, Candidates: []protocol.AuthenticationCandidate{base, root}}
	if _, err := s.MaterializeAuthenticationBatchWithPayloads(t.Context(), batch, s); err == nil {
		t.Fatal("missing metadata payload accepted")
	}
	if err := s.RequireMaterializedRoot(t.Context(), cid.MustParse(base.Root)); err == nil {
		t.Fatal("missing payload left a partially installed batch")
	}
	got, err := s.PutBlob(t.Context(), body, cid.Raw)
	if err != nil || !got.Equals(payload) {
		t.Fatalf("store metadata: %s %v", got, err)
	}
	if _, err := s.MaterializeAuthenticationBatchWithPayloads(t.Context(), batch, s); err != nil {
		t.Fatal(err)
	}
}

var errAuthenticationCommit = errors.New("injected atomic commit failure")

type failAuthenticationCommit struct {
	kvstore.KVStore
	fail bool
}

func (s *failAuthenticationCommit) Batch() kvstore.Batch {
	return &failAuthenticationBatch{Batch: s.KVStore.Batch(), store: s}
}

type failAuthenticationBatch struct {
	kvstore.Batch
	store *failAuthenticationCommit
}

func (b *failAuthenticationBatch) Commit(ctx context.Context) error {
	if b.store.fail {
		return errAuthenticationCommit
	}
	return b.Batch.Commit(ctx)
}

// Existing roots spend both relation traversal and dense authentication-node
// budgets; persisted-node hits must not bypass the latter.
func TestAuthenticationBatchDependencyBudgets(t *testing.T) {
	s := newBatchService(t, memory.New(), PersistAuth)
	batch := typedBatchFixture(t, s)
	if _, err := s.MaterializeAuthenticationBatchWithPayloads(t.Context(), batch, s); err != nil {
		t.Fatal(err)
	}
	reference := batch
	reference.Base = batch.Root
	reference.Candidates = nil
	for _, test := range []struct {
		name             string
		relations, nodes uint64
	}{
		{"relations", 1, maxAuthenticationRecoveryWork},
		{"nodes", maxMaterializationTraversalWork, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Exercise physical reads, independent of post-install active state.
			s.authenticationCache.Reset()
			budget := newMaterializationTraversalBudget(test.relations)
			budget.typedNodeReads = newMaterializationTraversalBudget(test.nodes)
			err := s.validateAuthenticationBatchDependencies(t.Context(), reference, budget)
			var limited *backend.ServiceError
			if !errors.As(err, &limited) || limited.Code != backend.ErrorResourceLimit {
				t.Fatalf("expected shared %s work limit, got %v", test.name, err)
			}
		})
	}
}

type batchVerificationCounter struct {
	commitment.Backend
	verifications int
}

func (s *batchVerificationCounter) ProfileID() maltcid.ProfileID { return maltcid.IPA256 }

func (s *batchVerificationCounter) VerifyIndex(root commitment.Value, index uint64, value commitment.Cell, proof []byte) (bool, error) {
	s.verifications++
	return s.Backend.VerifyIndex(root, index, value, proof)
}
func (s *batchVerificationCounter) Prove(root commitment.Value, values []commitment.Cell, index uint64) (commitment.Cell, []byte, error) {
	return s.Backend.(commitment.Prover).Prove(root, values, index)
}
func (s *batchVerificationCounter) BatchProve(root commitment.Value, values []commitment.Cell, indices []uint64) ([]commitment.Cell, []byte, error) {
	return s.Backend.(commitment.Prover).BatchProve(root, values, indices)
}

func TestAuthenticationBatchVerifiesCandidatesOnceAndSkipsExactRetry(t *testing.T) {
	for _, storage := range []string{PersistAuth, RebuildAuth} {
		t.Run(storage, func(t *testing.T) {
			primitive, err := ipa.NewCommitterScheme(ipa.ProfileDirect)
			if err != nil {
				t.Fatal(err)
			}
			counter := &batchVerificationCounter{Backend: primitive}
			s, err := New("batch", memory.New(), WithAuthenticationStorage(storage), WithCommitmentBackend(maltcid.BackendKindIPA, counter))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			batch := typedBatchFixture(t, s)
			counter.verifications = 0
			if err := authentication.ValidateBatch(t.Context(), s.engine, batch); err != nil {
				t.Fatal(err)
			}
			once := counter.verifications
			if once == 0 {
				t.Fatal("fixture exercised no cryptographic verification")
			}
			counter.verifications = 0
			if _, err := s.MaterializeAuthenticationBatchWithPayloads(t.Context(), batch, s); err != nil {
				t.Fatal(err)
			}
			if counter.verifications != once {
				t.Fatalf("verified %d times, one complete validation costs %d", counter.verifications, once)
			}
			counter.verifications = 0
			if _, err := s.MaterializeAuthenticationBatchWithPayloads(t.Context(), batch, s); err != nil {
				t.Fatal(err)
			}
			if counter.verifications != 0 {
				t.Fatalf("exact receipt retry repeated %d verifications", counter.verifications)
			}
		})
	}
}

func TestTypedAuthenticationOperationsUpdateNativeMetrics(t *testing.T) {
	s := newBatchService(t, memory.New(), PersistAuth)
	recorder := new(observability.Recorder)
	s.metrics = recorder
	s.table = observed.New(s.table, recorder)
	batch := typedBatchFixture(t, s)
	for range 2 {
		if _, err := s.MaterializeAuthenticationBatchWithPayloads(t.Context(), batch, s); err != nil {
			t.Fatal(err)
		}
	}
	q := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: batch.Root, Steps: [][]byte{[]byte("child")}, Operation: "resolve"}
	for range 2 {
		if _, err := s.Authenticate(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	selector := []byte("child")
	q.Steps, q.Operation, q.Label = nil, "binding", &selector
	if _, err := s.Authenticate(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	q.Profile = "retired"
	if _, err := s.Authenticate(t.Context(), q); err == nil {
		t.Fatal("invalid profile accepted")
	}
	if _, err := s.MaterializeAuthentication(t.Context(), batch.Candidates[len(batch.Candidates)-1]); err != nil {
		t.Fatal(err)
	}
	metrics := recorder.Snapshot()
	if metrics.Resolve.Requests != 2 || metrics.Resolve.Errors != 0 || metrics.Resolve.ProofBytes == 0 || metrics.Read.Requests != 2 || metrics.Read.Errors != 1 || metrics.Read.ProofBytes == 0 || metrics.Mutation.Requests != 2 || metrics.Structure.Requests != 1 || metrics.ArcTable.UpdateRequests == 0 {
		t.Fatalf("typed operations were not counted: %+v", metrics)
	}
}

func TestMissingSnapshotAndOuterBase(t *testing.T) {
	for _, mode := range []string{PersistAuth, RebuildAuth} {
		t.Run(mode, func(t *testing.T) {
			s := newBatchService(t, memory.New(), mode)
			batch := typedBatchFixture(t, s)
			if _, err := s.SnapshotAuthentication(t.Context(), cid.MustParse(batch.Base)); !errors.Is(err, maltprofile.ErrRootNotMaterialized) {
				t.Fatalf("missing snapshot: %v", err)
			}
			batch.Candidates = batch.Candidates[1:2]
			batch.Root = batch.Candidates[0].Root
			if _, err := s.MaterializeAuthenticationBatchWithPayloads(t.Context(), batch, s); !errors.Is(err, maltprofile.ErrRootNotMaterialized) {
				t.Fatalf("missing batch base: %v", err)
			}
		})
	}
}
