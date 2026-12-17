package embedded

import (
	"testing"

	"github.com/dewebprotocol/malt-client/storage/materializationcache"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/auth/commitment/kzg"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
)

func TestEmptyMapAbsenceProofCachesRootBoundEmptyNode(t *testing.T) {
	cache := newTestMaterializationCache(t)
	service, err := New("empty-cache-integration", memory.New(), WithMaterializationCache(cache))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}}
	root, err := service.BuildAuthentication(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("missing")
	service.authenticationCache.Reset() // exercise cold materialization recovery
	request := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: root.String(), Label: &value, Operation: "binding"}

	first := new(cachePhaseCollector)
	result, err := service.Authenticate(observability.WithObserver(t.Context(), first), request)
	if err != nil {
		t.Fatal(err)
	}
	if result.Binding == nil || result.Binding.Present {
		t.Fatal("empty-map proof unexpectedly found the missing key")
	}
	if first.count(observability.PhaseMaterializationSourceRead) == 0 {
		t.Fatalf("first empty-map proof phases = %#v, want authoritative node source read", first.samples)
	}

	second := new(cachePhaseCollector)
	result, err = service.Authenticate(observability.WithObserver(t.Context(), second), request)
	if err != nil {
		t.Fatal(err)
	}
	if result.Binding == nil || result.Binding.Present {
		t.Fatal("second empty-map proof unexpectedly found the missing key")
	}
	if second.count(observability.PhaseAuthenticationQueryHit) == 0 {
		t.Fatalf("second empty-map proof phases = %#v, want memory cache hit", second.samples)
	}
	if second.count(observability.PhaseMaterializationSourceRead) != 0 {
		t.Fatalf("second empty-map proof unexpectedly read authoritative node source: %#v", second.samples)
	}
}

func newTestMaterializationCache(t *testing.T) *materializationcache.Cache {
	t.Helper()
	scheme, err := kzg.NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	cache, err := materializationcache.New(t.Context(), memory.New(), materializationcache.Config{
		MemoryBytes:      1 << 20,
		DiskPayloadBytes: 1 << 20,
		WriteQueue:       4,
	}, map[maltcid.BackendKind]commitment.Backend{maltcid.BackendKindKZG: scheme})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	return cache
}

func TestNodeCacheLeavesArcTableCapabilitiesIntact(t *testing.T) {
	cache := newTestMaterializationCache(t)
	for _, mode := range []string{"versioned", "overwrite"} {
		t.Run(mode, func(t *testing.T) {
			service, err := New("capabilities", memory.New(), WithMaterializationCache(cache), WithArcTableMode(mode))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = service.Close() })
			_, snapshots := service.table.(arctable.SnapshotArcTable)
			_, branching := service.table.(arctable.BranchingArcTable)
			_, index := service.table.(arctable.MaterializedRootIndex)
			_, namespaces := service.table.(arctable.NamespaceCreator)
			if snapshots != (mode == "versioned") || branching != (mode == "versioned") || !index || !namespaces {
				t.Fatal("cache changed ArcTable capabilities")
			}
		})
	}
}
