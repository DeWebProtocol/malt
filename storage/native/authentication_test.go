package embedded

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	authbuiltin "github.com/dewebprotocol/malt-core/sdk/authentication/builtin"
	cid "github.com/ipfs/go-cid"
)

func TestTypedCandidatesPreserveInputsLineageAndRestart(t *testing.T) {
	for _, mode := range []string{"versioned", "overwrite"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			store := memory.New()
			service, err := New("typed", store, WithArcTableMode(mode), WithStoreOwnership(false))
			if err != nil {
				t.Fatal(err)
			}
			e := service.engine
			value := []byte{'a', '/', 0xff}
			state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, Entries: []engine.Entry{{Label: value, Target: cid.MustParse("bafkqaaa")}}}
			candidate, err := authentication.Prepare(ctx, e, state)
			if err != nil {
				t.Fatal(err)
			}
			root, err := service.MaterializeAuthentication(ctx, candidate)
			if err != nil || root != candidate.Root {
				t.Fatalf("materialize %s %v", root, err)
			}
			if view, err := service.SnapshotAuthentication(ctx, cid.MustParse(root)); err != nil || len(view.Entries) != len(state.Entries) {
				t.Fatal("typed merge view", err)
			}
			// Reopen over the same durable backend; the input view is not process state.
			if err := service.Close(); err != nil {
				t.Fatal(err)
			}
			service, err = New("typed", store, WithArcTableMode(mode), WithStoreOwnership(false))
			if err != nil {
				t.Fatal(err)
			}
			q := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: root, Operation: "binding", Steps: [][]byte{}, Label: &value}
			result, err := service.Authenticate(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			verifier, err := authbuiltin.NewVerifier(maltcid.KZG4096)
			if err != nil {
				t.Fatal(err)
			}
			if valid, err := authentication.Verify(verifier, q, result); err != nil || !valid {
				t.Fatalf("read %v %v", valid, err)
			}
			loaded, err := service.AuthenticationCandidate(ctx, cid.MustParse(root))
			if err != nil {
				t.Fatal(err)
			}
			if err := authentication.ValidateCandidate(ctx, e, loaded); err != nil {
				t.Fatal(err)
			}
			loaded.State.Entries = append(loaded.State.Entries, engine.Entry{Label: []byte("@payload"), Target: cid.MustParse("bafkqaaa")})
			next, err := authentication.Prepare(ctx, e, loaded.State)
			if err != nil {
				t.Fatal(err)
			}
			next.Previous = root
			if _, err := service.MaterializeAuthentication(ctx, next); err != nil {
				t.Fatal(err)
			}
			after, err := service.AuthenticationCandidate(ctx, cid.MustParse(next.Root))
			if err != nil || len(after.State.Entries) != 2 {
				t.Fatalf("lineage read %v", err)
			}
			if err := service.ValidateMaterializedRoot(ctx, cid.MustParse(next.Root)); err != nil {
				t.Fatal(err)
			}
			if mode == "versioned" {
				before, err := service.AuthenticationCandidate(ctx, cid.MustParse(root))
				if err != nil || len(before.State.Entries) != 1 {
					t.Fatalf("historical view %v", err)
				}
			}
			wrong, err := New("other-scope", store, WithStoreOwnership(false))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := wrong.Authenticate(ctx, q); err == nil {
				t.Fatal("cross-scope typed nodes leaked")
			}
		})
	}
}

func TestOverwriteReplacesCompleteCandidateWithoutPrevious(t *testing.T) {
	service, err := New("replace-typed", memory.New(), WithArcTableMode("overwrite"))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	e := service.engine
	for _, label := range []string{"a", "b"} {
		state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, Entries: []engine.Entry{{Label: []byte(label), Target: cid.MustParse("bafkqaaa")}}}
		candidate, err := authentication.Prepare(t.Context(), e, state)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = service.MaterializeAuthentication(t.Context(), candidate); err != nil {
			t.Fatal(err)
		}
		root := cid.MustParse(candidate.Root)
		loaded, err := service.AuthenticationCandidate(t.Context(), root)
		if err != nil {
			t.Fatal(err)
		}
		if len(loaded.State.Entries) != 1 || string(loaded.State.Entries[0].Label) != label {
			t.Fatalf("stale input survived overwrite: %+v", loaded.State)
		}
		if err = service.ValidateMaterializedRoot(t.Context(), root); err != nil {
			t.Fatal(err)
		}
	}
}

// A queued candidate must leave the scope available for lifecycle transitions
// while an existing writer owns serialization. This gate exposes that lease
// boundary without relying on cryptographic work to create contention.
type typedLeaseGate struct{ mu sync.RWMutex }

func (g *typedLeaseGate) AcquireReadable(context.Context, string) (func(), error) {
	g.mu.RLock()
	return g.mu.RUnlock, nil
}
func (g *typedLeaseGate) AcquireWritable(ctx context.Context, scope string) (func(), error) {
	return g.AcquireReadable(ctx, scope)
}

func TestQueuedTypedWriterDoesNotHoldScopeLease(t *testing.T) {
	gate := &typedLeaseGate{}
	service, err := New("typed-lock-order", memory.New(), WithScopeGate(gate))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	candidate, err := authentication.Prepare(t.Context(), service.engine, engine.State{
		Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096},
		Entries:    []engine.Entry{{Label: []byte("name"), Target: cid.MustParse("bafkqaaa")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	service.authenticationMu.Lock()
	locked := true
	defer func() {
		if locked {
			service.authenticationMu.Unlock()
		}
	}()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		_, err := service.MaterializeAuthentication(t.Context(), candidate)
		done <- err
	}()
	<-started
	// Give the contending writer a scheduling interval to reach its wait.
	// Old ordering acquires and keeps a read lease throughout this interval.
	select {
	case err := <-done:
		t.Fatalf("candidate bypassed writer serialization: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	transitionCanProceed := gate.mu.TryLock()
	if transitionCanProceed {
		gate.mu.Unlock()
	}
	service.authenticationMu.Unlock()
	locked = false
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued candidate failed to resume")
	}
	if !transitionCanProceed {
		t.Fatal("queued typed writer held a scope lease and blocked its lifecycle transition")
	}
}
