package embedded

import (
	"context"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/storage/arctable"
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

func TestRebuildAuthRestartLineageAndMetadata(t *testing.T) {
	for _, mode := range []string{PersistAuth, RebuildAuth} {
		for _, layout := range []maltcid.Layout{maltcid.Map, maltcid.List} {
			t.Run(mode+"/"+string(rune('0'+layout)), func(t *testing.T) {
				store := memory.New()
				service, err := New("recovery", store, WithAuthenticationStorage(mode), WithStoreOwnership(false))
				if err != nil {
					t.Fatal(err)
				}
				e := service.engine
				d := maltcid.RootDescriptor{DerivationProfile: uint8(derivation.Direct), Layout: layout, Profile: maltcid.KZG4096}
				selector := coordinate.EncodeIndex(0)
				if layout == maltcid.Map {
					d.DerivationProfile = uint8(derivation.SHA256)
					selector = []byte("name")
				}
				state := engine.State{Descriptor: d, Entries: []engine.Entry{{Label: selector, Target: cid.MustParse("bafkqaaa")}}}
				if layout == maltcid.List {
					state.PayloadCID = cid.MustParse("bafkqaaa")
				}
				base, err := authentication.Prepare(t.Context(), e, state)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := service.MaterializeAuthentication(t.Context(), base); err != nil {
					t.Fatal(err)
				}
				if layout == maltcid.List {
					state.PayloadCID = cid.Undef
				} else {
					state.Entries = []engine.Entry{}
				}
				next, err := authentication.PrepareUpdate(t.Context(), e, base, state)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := service.MaterializeAuthentication(t.Context(), next); err != nil {
					t.Fatal(err)
				}
				// A -> B -> A reuses the original recovery representation.
				again := base
				again.Previous = next.Root
				if _, err := service.MaterializeAuthentication(t.Context(), again); err != nil {
					t.Fatal(err)
				}
				service, err = New("recovery", store, WithAuthenticationStorage(mode), WithStoreOwnership(false))
				if err != nil {
					t.Fatal(err)
				}
				for _, candidate := range []protocol.AuthenticationCandidate{base, next} {
					root := cid.MustParse(candidate.Root)
					ref, _, err := maltcid.RootNode(root)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := service.authNodes().GetNode(t.Context(), ref); mode == RebuildAuth && err == nil {
						t.Fatal("RebuildAuth persisted authentication nodes")
					}
					if err := service.RequireMaterializedRoot(t.Context(), root); err != nil {
						t.Fatal("admission", err)
					}
					q := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: root.String(), Steps: [][]byte{}, Operation: "binding", Label: &selector}
					result, err := service.Authenticate(t.Context(), q)
					if err != nil {
						t.Fatal("cold proof", err)
					}
					if ok, err := authentication.Verify(e, q, result); !ok || err != nil {
						t.Fatalf("verify: %v %v", ok, err)
					}
					if err := service.ValidateMaterializedRoot(t.Context(), root); err != nil {
						t.Fatal("validation", err)
					}
					if err := service.CreateReachableSnapshots(t.Context(), root); err != nil {
						t.Fatal("snapshot", err)
					}
					got, err := service.AuthenticationCandidate(t.Context(), root)
					if err != nil {
						t.Fatal(err)
					}
					if !got.State.PayloadCID.Equals(candidate.State.PayloadCID) {
						t.Fatal("lost payload metadata")
					}
					if err := authentication.ValidateCandidate(t.Context(), e, got); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

type corruptTypedState struct {
	arctable.ArcTable
	root cid.Cid
	arcs arcset.ArcSet
}

func (c corruptTypedState) SnapshotWithWorkBudget(ctx context.Context, namespace string, root cid.Cid, b arctable.WorkBudget) (arcset.ArcSet, error) {
	if root.Equals(c.root) && strings.HasPrefix(namespace, "gateway/auth-labels/2/") {
		return c.arcs, nil
	}
	return c.ArcTable.SnapshotWithWorkBudget(ctx, namespace, root, b)
}
func TestRebuildAuthRejectsCorruptStateAndBudgetExhaustion(t *testing.T) {
	service, err := New("corrupt-recovery", memory.New(), WithAuthenticationStorage(RebuildAuth), WithAuthenticationCacheBytes(0))
	if err != nil {
		t.Fatal(err)
	}
	e := service.engine
	state := engine.State{Descriptor: maltcid.RootDescriptor{DerivationProfile: uint8(derivation.Direct), Layout: maltcid.List, Profile: maltcid.KZG4096}, PayloadCID: cid.MustParse("bafkqaaa"), Entries: []engine.Entry{{Label: coordinate.EncodeIndex(0), Target: cid.MustParse("bafkqaaa")}}}
	candidate, err := authentication.Prepare(t.Context(), e, state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.MaterializeAuthentication(t.Context(), candidate); err != nil {
		t.Fatal(err)
	}
	root := cid.MustParse(candidate.Root)
	if _, err := service.authenticationNodes(t.Context(), root, newMaterializationTraversalBudget(1)); err == nil {
		t.Fatal("recovery ignored work budget")
	}
	state.PayloadCID = cid.Undef
	forged, err := encodeTypedState(state)
	if err != nil {
		t.Fatal(err)
	}
	service.table = corruptTypedState{ArcTable: service.table, root: root, arcs: forged}
	if _, err := service.authenticationNodes(t.Context(), root, nil); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("accepted corrupt recovery: %v", err)
	}
	if service.authenticationCache.get(service.authenticationCacheKey(root)) != nil {
		t.Fatal("cached failed recovery")
	}
}

func TestAuthenticationPolicySwitchAndSharedCache(t *testing.T) {
	store := memory.New()
	cache := NewAuthenticationCache(256 << 10)
	first, err := New("first", store, WithAuthenticationStorage(RebuildAuth), WithAuthenticationCache(cache), WithStoreOwnership(false))
	if err != nil {
		t.Fatal(err)
	}
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, Entries: []engine.Entry{{Label: []byte("a"), Target: cid.MustParse("bafkqaaa")}}}
	candidate, err := authentication.Prepare(t.Context(), first.engine, state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.MaterializeAuthentication(t.Context(), candidate); err != nil {
		t.Fatal(err)
	}
	root := cid.MustParse(candidate.Root)
	if _, err := first.authenticationNodes(t.Context(), root, nil); err != nil {
		t.Fatal(err)
	}
	other, err := New("other", store, WithAuthenticationStorage(RebuildAuth), WithAuthenticationCache(cache), WithStoreOwnership(false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.AuthenticationCandidate(t.Context(), root); err == nil {
		t.Fatal("shared cache bypassed scope relation ownership")
	}
	switched, err := New("first", store, WithAuthenticationStorage(PersistAuth), WithAuthenticationCache(cache), WithStoreOwnership(false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := switched.AuthenticationCandidate(t.Context(), root); err != nil {
		t.Fatal("policy switch lost readable Root", err)
	}
	ref, _, err := maltcid.RootNode(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := switched.authNodes().GetNode(t.Context(), ref); err != nil {
		t.Fatal("policy switch did not persist reconstructed nodes", err)
	}
	if err := switched.ValidateMaterializedRoot(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	if err := switched.CreateReachableSnapshots(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.bytes > cache.capacity {
		t.Fatal("shared cache exceeded process budget")
	}
}
