package embedded

import (
	"bytes"
	"context"
	"errors"
	"testing"

	maltprofile "github.com/dewebprotocol/malt-client/node/profile"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/node/scope"
	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/arctable/observed"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/coordinate"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

type cachePhaseCollector struct{ samples []observability.Sample }

func (c *cachePhaseCollector) ObservePhase(sample observability.Sample) {
	c.samples = append(c.samples, sample)
}

func (c *cachePhaseCollector) count(phase observability.Phase) int {
	count := 0
	for _, sample := range c.samples {
		if sample.Phase == phase {
			count++
		}
	}
	return count
}

func embeddedTestCID(t *testing.T, value string) cid.Cid {
	t.Helper()
	digest, err := mh.Sum([]byte(value), mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	return cid.NewCidV1(cid.Raw, digest)
}

func TestGatewayOwnsMaterializationAndProducesVerifiableAuthentication(t *testing.T) {
	s := newBatchService(t, memory.New(), PersistAuth)
	candidate := typedBatchFixture(t, s).Candidates[1]
	root, err := s.MaterializeAuthentication(t.Context(), candidate)
	if err != nil {
		t.Fatal(err)
	}
	q := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: root, Steps: [][]byte{[]byte("@payload")}, Operation: "resolve"}
	result, err := s.Authenticate(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := authentication.Verify(s.engine, q, result); err != nil || !ok {
		t.Fatal("independent verification", err)
	}
}

func TestCreateReachableSnapshotsRetainsEveryTypedStateAndRoot(t *testing.T) {
	for _, mode := range []string{PersistAuth, RebuildAuth} {
		t.Run(mode, func(t *testing.T) {
			s := newBatchService(t, memory.New(), mode)
			// Prefix -> measured Positional -> nested Prefix, including a later index.
			leaf, err := s.BuildAuthentication(t.Context(), prefixFixture("leaf", cid.MustParse("bafkqaaa")))
			if err != nil {
				t.Fatal(err)
			}
			entries := []engine.Entry{{Label: coordinate.EncodeIndex(0), Target: cid.MustParse("bafkqaaa")}, {Label: coordinate.EncodeIndex(1), Target: leaf}}
			seq, err := s.BuildAuthentication(t.Context(), engine.State{Descriptor: maltcid.RootDescriptor{DerivationProfile: uint8(derivation.Direct), Layout: maltcid.List, Profile: maltcid.IPA256}, Entries: entries})
			if err != nil {
				t.Fatal(err)
			}
			parent, err := s.BuildAuthentication(t.Context(), prefixFixture("payload", seq))
			if err != nil {
				t.Fatal(err)
			}
			if err := s.CreateReachableSnapshots(t.Context(), parent); err != nil {
				t.Fatal(err)
			}
			for _, root := range []cid.Cid{parent, seq, leaf} {
				got, err := s.AuthenticationCandidate(t.Context(), root)
				if err != nil {
					t.Fatal(err)
				}
				if got.Root != root.String() {
					t.Fatal("snapshot changed Root")
				}
				if err := authentication.ValidateCandidate(t.Context(), s.engine, got); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func prefixFixture(label string, target cid.Cid) engine.State {
	return engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.IPA256}, Entries: []engine.Entry{{Label: []byte(label), Target: target}}}
}

func TestRequireMaterializedRootUsesDurableMarkerWithoutSnapshot(t *testing.T) {
	metrics := new(observability.Recorder)
	s := newBatchService(t, memory.New(), PersistAuth)
	s.metrics = metrics
	s.table = observed.New(s.table, metrics)
	root, err := s.BuildAuthentication(t.Context(), prefixFixture("p", cid.MustParse("bafkqaaa")))
	if err != nil {
		t.Fatal(err)
	}
	before := metrics.Snapshot().ArcTable.SnapshotRequests
	if err := s.RequireMaterializedRoot(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	if got := metrics.Snapshot().ArcTable.SnapshotRequests; got != before {
		t.Fatal("placement check loaded full state")
	}
	if err := s.ValidateMaterializedRoot(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	if got := metrics.Snapshot().ArcTable.SnapshotRequests; got <= before {
		t.Fatal("integrity check omitted retained state")
	}
}

func TestMaterializedTypedStateRejectsMissingAndChangedInputs(t *testing.T) {
	s := newBatchService(t, memory.New(), RebuildAuth)
	prepared, err := authentication.Prepare(t.Context(), s.engine, prefixFixture("p", cid.MustParse("bafkqaaa")))
	if err != nil {
		t.Fatal(err)
	}
	root := cid.MustParse(prepared.Root)
	for _, check := range []func(context.Context, cid.Cid) error{s.RequireMaterializedRoot, s.ValidateMaterializedRoot, s.CreateReachableSnapshots} {
		if err := check(t.Context(), root); !errors.Is(err, maltprofile.ErrRootNotMaterialized) {
			t.Fatal("missing Root accepted", err)
		}
	}
	if _, err := s.MaterializeAuthentication(t.Context(), prepared); err != nil {
		t.Fatal(err)
	}
	arcs, err := encodeTypedState(prefixFixture("changed", cid.MustParse("bafkqaaa")))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.table.(arctable.SnapshotArcTable).CreateSnapshot(t.Context(), s.typedNamespace(), root, arcs); err != nil {
		t.Fatal(err)
	}
	if err := s.ValidateMaterializedRoot(t.Context(), root); err == nil {
		t.Fatal("changed retained input view accepted")
	}
}

func TestValidateMaterializedRootsSharesBudgetDeduplicatesAndLeases(t *testing.T) {
	s := newBatchService(t, memory.New(), PersistAuth)
	gate := new(countingScopeGate)
	s.gate = gate
	roots := []cid.Cid{}
	for _, label := range []string{"a", "b"} {
		root, err := s.BuildAuthentication(t.Context(), prefixFixture(label, cid.MustParse("bafkqaaa")))
		if err != nil {
			t.Fatal(err)
		}
		roots = append(roots, root)
	}
	measured := newMaterializationTraversalBudget(100)
	if err := s.validateMaterializedRootsWithBudget(t.Context(), roots[:1], measured); err != nil {
		t.Fatal(err)
	}
	cost := uint64(100) - measured.remaining
	if cost == 0 {
		t.Fatal("no bounded work")
	}
	if err := s.validateMaterializedRootsWithBudget(t.Context(), []cid.Cid{roots[0], roots[0]}, newMaterializationTraversalBudget(cost)); err != nil {
		t.Fatal("duplicate repeated work", err)
	}
	err := s.validateMaterializedRootsWithBudget(t.Context(), roots, newMaterializationTraversalBudget(cost))
	var serviceErr *backend.ServiceError
	if !errors.As(err, &serviceErr) || serviceErr.Code != backend.ErrorResourceLimit {
		t.Fatal("aggregate budget omitted", err)
	}
	gate.readAcquires = 0
	gate.readReleases = 0
	if err := s.ValidateMaterializedRoots(t.Context(), roots); err != nil {
		t.Fatal(err)
	}
	if gate.readAcquires != 1 || gate.readReleases != 1 {
		t.Fatal("lease was not request-wide")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.ValidateMaterializedRoots(ctx, roots); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

type countingScopeGate struct{ readAcquires, readReleases int }

func (g *countingScopeGate) AcquireReadable(context.Context, string) (func(), error) {
	g.readAcquires++
	return func() { g.readReleases++ }, nil
}
func (*countingScopeGate) AcquireWritable(context.Context, string) (func(), error) {
	return func() {}, nil
}

func TestExecutionScopeGatesTypedWritesAndArchivedReads(t *testing.T) {
	store := memory.New()
	registry, err := scope.NewRegistry(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.Ensure(t.Context(), "batch"); err != nil {
		t.Fatal(err)
	}
	s := newBatchService(t, store, PersistAuth)
	s.gate = registry
	state := prefixFixture("p", cid.MustParse("bafkqaaa"))
	root, err := s.BuildAuthentication(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.Transition(t.Context(), "batch", scope.StateReadOnly); err != nil {
		t.Fatal(err)
	}
	q := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: root.String(), Steps: [][]byte{state.Entries[0].Label}, Operation: "resolve"}
	if _, err = s.Authenticate(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	if _, err = s.BuildAuthentication(t.Context(), state); err == nil {
		t.Fatal("read-only scope accepted write")
	}
	if _, err = registry.Transition(t.Context(), "batch", scope.StateArchived); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Authenticate(t.Context(), q); err == nil {
		t.Fatal("archived scope accepted read")
	}
}
func TestGatewayOwnsCASAndValidatesStoredPayloads(t *testing.T) {
	service, err := New("test", memory.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })

	payload := []byte("gateway-owned payload")
	key, err := service.PutBlob(context.Background(), payload, cid.Raw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := service.GetBlob(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("GetBlob() = %q, want %q", got, payload)
	}
	present, err := service.HasBlob(context.Background(), key)
	if err != nil || !present {
		t.Fatalf("HasBlob() = %t, %v", present, err)
	}
}

func TestEmbeddedCASRejectsOversizedBoundedReadFromSizeMetadata(t *testing.T) {
	service, err := New("test", memory.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	key, err := service.PutBlob(t.Context(), []byte("bounded payload"), cid.Raw)
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.GetBlobBounded(t.Context(), key, 4)
	var tooLarge *backend.BlobTooLargeError
	if !errors.Is(err, backend.ErrBlobTooLarge) || !errors.As(err, &tooLarge) || tooLarge.Limit != 4 {
		t.Fatalf("bounded read error = %#v", err)
	}
}

func TestEmbeddedCASBoundedReadRejectsMissingSizeMetadata(t *testing.T) {
	store := memory.New()
	service, err := New("test", store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	payload := []byte("bounded payload")
	key, err := service.PutBlob(t.Context(), payload, cid.Raw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := service.GetBlobBounded(t.Context(), key, int64(len(payload)))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("bounded read = %q, %v", got, err)
	}
	if err := store.Delete(t.Context(), blobSizeKey(key)); err != nil {
		t.Fatal(err)
	}
	_, err = service.GetBlobBounded(t.Context(), key, int64(len(payload)))
	var serviceErr *backend.ServiceError
	if !errors.As(err, &serviceErr) || serviceErr.Code != backend.ErrorUnavailable {
		t.Fatalf("missing size metadata error = %#v", err)
	}

	missing := cid.MustParse("bafkqaaa")
	_, err = service.GetBlobBounded(t.Context(), missing, 1)
	if !errors.As(err, &serviceErr) || serviceErr.Code != backend.ErrorNotFound {
		t.Fatalf("missing bounded read error = %#v", err)
	}
}
