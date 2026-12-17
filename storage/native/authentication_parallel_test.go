package embedded

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/storage"
	"github.com/dewebprotocol/malt-client/storage/arctable"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/arcset/materializer"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/auth/commitment/ipa"
	"github.com/dewebprotocol/malt-core/auth/coordinate"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

type openingHookBackend struct {
	commitment.Backend
	beforeOpen func(commitment.Value)
}

func (*openingHookBackend) ProfileID() maltcid.ProfileID { return maltcid.IPA256 }

func (b *openingHookBackend) PrepareOpening(root commitment.Value, cells []commitment.Cell) (commitment.Opening, error) {
	o, err := b.Backend.(commitment.PreparedProver).PrepareOpening(root, cells)
	if err != nil {
		return nil, err
	}
	return &hookOpening{Opening: o, beforeOpen: b.beforeOpen}, nil
}

type hookOpening struct {
	commitment.Opening
	beforeOpen func(commitment.Value)
}

func (o *hookOpening) Open(index uint64) (commitment.Cell, []byte, error) {
	if o.beforeOpen != nil {
		o.beforeOpen(o.Root())
	}
	return o.Opening.Open(index)
}

// The gate makes overlap observable without assuming any cryptographic timing:
// all three Roots must enter Open before any of them can finish its proof.
func TestAuthenticateComposedProofsOverlap(t *testing.T) {
	previous := runtime.GOMAXPROCS(3)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	for _, operation := range []string{"binding", "resolve", "range"} {
		for _, mode := range []string{PersistAuth, RebuildAuth} {
			t.Run(operation+"/"+mode, func(t *testing.T) {
				primitive, err := ipa.NewCommitterScheme(ipa.ProfileDirect)
				if err != nil {
					t.Fatal(err)
				}
				backend := &openingHookBackend{Backend: primitive}
				s, err := New("parallel", memory.New(), WithAuthenticationStorage(mode), WithCommitmentBackend(maltcid.BackendKindIPA, backend))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				q := composedQueryFixture(t, s, operation)
				// Exercise recovery and its shared request budget as well as proofs.
				s.authenticationCache.Reset()
				entered := make(chan string, 3)
				release := make(chan struct{})
				var releaseOnce sync.Once
				unblock := func() { releaseOnce.Do(func() { close(release) }) }
				defer unblock()
				var mu sync.Mutex
				seen := map[string]bool{}
				backend.beforeOpen = func(root commitment.Value) {
					mu.Lock()
					first := !seen[root.String()]
					seen[root.String()] = true
					mu.Unlock()
					if first {
						entered <- root.String()
					}
					<-release
				}
				type outcome struct {
					result protocol.AuthenticationResult
					err    error
				}
				done := make(chan outcome, 1)
				collector := new(cachePhaseCollector) // deliberately requires serialized callbacks
				ctx := observability.WithObserver(t.Context(), collector)
				go func() {
					result, err := s.Authenticate(ctx, q)
					done <- outcome{result, err}
				}()
				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				for count := 0; count < 3; count++ {
					select {
					case <-entered:
					case result := <-done:
						t.Fatalf("proof execution ended before all Roots started: %v", result.err)
					case <-timer.C:
						unblock()
						result := <-done
						t.Fatalf("only %d of 3 Roots entered Open concurrently; result error: %v", count, result.err)
					}
				}
				unblock()
				got := <-done
				backend.beforeOpen = nil
				if got.err != nil {
					t.Fatal(got.err)
				}
				if valid, err := authentication.Verify(s.engine, q, got.result); err != nil || !valid {
					t.Fatalf("independent verification: %v, %v", valid, err)
				}
				want, err := authentication.ExecuteWithRoots(t.Context(), s.engine, q, func(ctx context.Context, root cid.Cid) (materializer.NodeLookup, error) {
					return s.authenticationNodes(ctx, root, nil)
				})
				if err != nil {
					t.Fatal(err)
				}
				gotJSON, err := json.Marshal(got.result)
				if err != nil {
					t.Fatal(err)
				}
				wantJSON, err := json.Marshal(want)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(gotJSON, wantJSON) {
					t.Fatalf("parallel result differs from sequential Core result\ngot: %s\nwant: %s", gotJSON, wantJSON)
				}
				if collector.count(observability.PhaseOpeningGeneration) < 3 {
					t.Fatal("parallel proof phase observations were lost")
				}
			})
		}
	}
}

func composedQueryFixture(t *testing.T, s *Service, operation string) protocol.AuthenticationRequest {
	t.Helper()
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.List, DerivationProfile: uint8(derivation.Direct), Profile: maltcid.IPA256}}
	for i := uint64(0); i < 3; i++ {
		state.Entries = append(state.Entries, engine.Entry{Label: coordinate.EncodeIndex(i), Target: embeddedTestCID(t, fmt.Sprint(i))})
	}
	current, err := s.BuildAuthentication(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"inner", "outer"} {
		current, err = s.BuildAuthentication(t.Context(), prefixFixture(label, current))
		if err != nil {
			t.Fatal(err)
		}
	}
	q := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: current.String(), Steps: [][]byte{[]byte("outer"), []byte("inner")}, Operation: operation}
	label := coordinate.EncodeIndex(1)
	switch operation {
	case "resolve":
		q.Steps = append(q.Steps, label)
	case "binding":
		q.Label = &label
	case "range":
		start, end := uint64(1), uint64(3)
		q.Start, q.End = &start, &end
	}
	return q
}

func TestAuthenticateComposedProofsFailClosed(t *testing.T) {
	for _, operation := range []string{"binding", "range"} {
		t.Run(operation, func(t *testing.T) {
			s := newBatchService(t, memory.New(), RebuildAuth)
			q := composedQueryFixture(t, s, operation)
			root := cid.MustParse(q.Root)
			for _, step := range q.Steps {
				relation, err := s.lookupRelation(t.Context(), root, step)
				if err != nil {
					t.Fatal(err)
				}
				root = relation.target
			}
			state, err := s.retainedAuthenticationState(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			for i, entry := range state.Entries {
				if bytes.Equal(entry.Label, coordinate.EncodeIndex(1)) {
					state.Entries[i].Target = embeddedTestCID(t, "wrong retained target")
				}
			}
			arcs, err := encodeTypedState(state)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.table.(arctable.SnapshotArcTable).CreateSnapshot(t.Context(), s.typedNamespace(), root, arcs); err != nil {
				t.Fatal(err)
			}
			result, err := s.Authenticate(t.Context(), q)
			if err == nil {
				t.Fatal("retained relation mismatch accepted")
			}
			if result.Profile != "" || len(result.Traversal.Results) != 0 || result.Binding != nil || result.Range != nil {
				t.Fatal("failed parallel request returned partial evidence")
			}
			if s.authenticationCache.Stats().Query.Entries != 0 {
				t.Fatal("failed parallel request entered result cache")
			}
		})
	}
}

func TestAuthenticateComposedAbsenceStopsSuffix(t *testing.T) {
	s := newBatchService(t, memory.New(), PersistAuth)
	q := composedQueryFixture(t, s, "binding")
	q.Steps = [][]byte{[]byte("outer"), []byte("absent"), []byte("unvisited")}
	collector := new(cachePhaseCollector)
	result, err := s.Authenticate(observability.WithObserver(t.Context(), collector), q)
	if err != nil {
		t.Fatal(err)
	}
	if result.AbsentStep == nil || *result.AbsentStep != 1 || len(result.Traversal.Results) != 2 || result.Binding != nil {
		t.Fatalf("incorrect terminal absence: %+v", result)
	}
	if valid, err := authentication.Verify(s.engine, q, result); err != nil || !valid {
		t.Fatalf("absence verification: %v, %v", valid, err)
	}
	if got := collector.count(observability.PhaseOpeningGeneration); got != 2 {
		t.Fatalf("opened %d nodes, expected only the two reached Roots", got)
	}
}

func TestAuthenticationProofFailureCancelsAndDrainsWorkers(t *testing.T) {
	previous := runtime.GOMAXPROCS(2)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	failed := errors.New("proof failed")
	started := make(chan struct{})
	var drained, queuedRan atomic.Bool
	jobs := []func(context.Context) error{
		func(ctx context.Context) error {
			select {
			case <-started:
				return failed
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			drained.Store(true)
			return ctx.Err()
		},
		func(context.Context) error { queuedRan.Store(true); return nil },
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := runAuthenticationProofs(ctx, jobs, nil); !errors.Is(err, failed) {
		t.Fatalf("lost original proof error: %v", err)
	}
	if !drained.Load() || queuedRan.Load() {
		t.Fatalf("drained=%v queued job ran=%v", drained.Load(), queuedRan.Load())
	}
}

func TestAuthenticationRecoveryBudgetIsSharedByParallelProofs(t *testing.T) {
	budget := newMaterializationTraversalBudget(13)
	var allowed, limited atomic.Int32
	children := make(chan *materializationTraversalBudget, 64)
	var workers sync.WaitGroup
	for range 64 {
		workers.Go(func() {
			children <- budget.authenticationReads()
			err := budget.Spend(1)
			var limit *backend.ServiceError
			switch {
			case err == nil:
				allowed.Add(1)
			case errors.As(err, &limit) && limit.Code == backend.ErrorResourceLimit:
				limited.Add(1)
			default:
				t.Errorf("unexpected budget result: %v", err)
			}
		})
	}
	workers.Wait()
	close(children)
	if allowed.Load() != 13 || limited.Load() != 51 {
		t.Fatalf("shared budget: allowed=%d limited=%d", allowed.Load(), limited.Load())
	}
	for child := range children {
		if child != budget.authenticationReads() {
			t.Fatal("parallel proofs received separate node-read budgets")
		}
	}
}
