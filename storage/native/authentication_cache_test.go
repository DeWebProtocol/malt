package embedded

import (
	"context"
	"testing"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-core/auth/commitment"
	"github.com/dewebprotocol/malt-core/auth/commitment/kzg"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
	cid "github.com/ipfs/go-cid"
)

func TestAuthenticationCacheLayers(t *testing.T) {
	for _, mode := range []string{PersistAuth, RebuildAuth} {
		t.Run(mode, func(t *testing.T) {
			cache := NewAuthenticationCacheWithOpeningBudget(4<<20, 1<<20)
			recorder := new(observability.Recorder)
			service, err := New("layers", memory.New(), WithAuthenticationStorage(mode), WithAuthenticationCache(cache), WithMetrics(recorder))
			if err != nil {
				t.Fatal(err)
			}
			state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}, Entries: []engine.Entry{{Label: []byte("one"), Target: cid.MustParse("bafkqaaa")}, {Label: []byte("two"), Target: cid.MustParse("bafkqaaa")}}}
			candidate, err := authentication.Prepare(t.Context(), service.engine, state)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.MaterializeAuthentication(t.Context(), candidate); err != nil {
				t.Fatal(err)
			}
			query := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: candidate.Root, Operation: "binding", Steps: [][]byte{}, Label: &state.Entries[0].Label}
			phases := new(cachePhaseCollector)
			ctx := observability.WithObserver(t.Context(), phases)
			first, err := service.Authenticate(ctx, query)
			if err != nil {
				t.Fatal(err)
			}
			cold := cache.Stats()
			coldOpens := phases.count(observability.PhaseOpeningGeneration)
			if coldOpens == 0 {
				t.Fatal("cold openings were not measured")
			}
			wire, err := protocol.EncodeProofList(query, first)
			if err != nil {
				t.Fatal(err)
			}
			if cold.Nodes.Bytes == 0 || cold.Preparation.Bytes == 0 || cold.Query.Bytes == 0 || cold.Openings.Bytes == 0 {
				t.Fatalf("missing layer: %+v", cold)
			}
			first.Binding.Present = false // mutating a returned response cannot corrupt cache
			result, err := service.Authenticate(t.Context(), query)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := authentication.Verify(service.engine, query, result); !ok || err != nil {
				t.Fatalf("cached response: %v %v", ok, err)
			}
			if cache.Stats().Query.Hits != 1 {
				t.Fatal("not a query hit")
			}
			if got, want := recorder.Snapshot().Read.ProofBytes, 2*uint64(len(wire)); got != want {
				t.Fatalf("cold and cached query proof bytes = %d, want %d", got, want)
			}
			// Bypass the whole-query result while retaining primitive openings.
			cache.query.clear()
			if _, err := service.Authenticate(ctx, query); err != nil {
				t.Fatal(err)
			}
			warm := cache.Stats()
			if phases.count(observability.PhaseOpeningGeneration) != coldOpens {
				t.Fatal("opening cache hit counted as proof generation")
			}
			if warm.Nodes.Hits+warm.Writers.Hits == 0 || warm.Preparation.Hits == 0 || warm.Openings.Hits == 0 {
				t.Fatalf("not warm: %+v", warm)
			}
			query.Label = &state.Entries[1].Label
			if _, err := service.Authenticate(t.Context(), query); err != nil {
				t.Fatal(err)
			}
			if cache.Stats().Query.Misses != 2 {
				t.Fatal("selector was omitted from query identity")
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := service.Authenticate(ctx, query); err == nil {
				t.Fatal("canceled hot read succeeded")
			}
			stats := cache.Stats()
			total := stats.Nodes.Bytes + stats.Preparation.Bytes + stats.Query.Bytes + stats.Writers.Bytes
			if total > 4<<20 {
				t.Fatal("total budget exceeded")
			}
			cache.ResetProofs()
			if cache.Stats().Openings.Entries != 0 {
				t.Fatal("reset retained opening proofs")
			}
			cache.Reset()
			if cache.Stats().Nodes.Bytes+cache.Stats().Preparation.Bytes+cache.Stats().Query.Bytes+cache.Stats().Writers.Bytes != 0 {
				t.Fatal("reset retained bytes")
			}
		})
	}
}

type preparationVerificationCounter struct {
	*kzg.Scheme
	verified int
}

func (s *preparationVerificationCounter) VerifyIndex(root commitment.Value, index uint64, cell commitment.Cell, proof []byte) (bool, error) {
	s.verified++
	return s.Scheme.VerifyIndex(root, index, cell, proof)
}

func TestAuthenticationPreparationCachesUntrustedWitnessesByFullInput(t *testing.T) {
	scheme, err := kzg.NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	counter := &preparationVerificationCounter{Scheme: scheme}
	b := &preparedBackend{Backend: counter, prover: counter, profile: maltcid.KZG4096, context: "test", ctx: t.Context(), cache: newBoundedAuthCache(1 << 20), openings: newBoundedAuthCache(1 << 20)}
	cells := []commitment.Cell{commitment.NewCell([]byte("a")), commitment.NewCell([]byte("b"))}
	root, err := scheme.Commit(cells)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := b.PrepareOpening(root, cells)
	if err != nil {
		t.Fatal(err)
	}
	if b.cache.stats().Entries != 1 {
		t.Fatal("preparation was not cached")
	}
	value, proof, err := prepared.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	if valid, err := scheme.VerifyIndex(root, 0, value, proof); err != nil || !valid {
		t.Fatalf("valid witness: %v %v", valid, err)
	}
	good := commitment.CloneCells(cells)
	cells[1] = commitment.NewCell([]byte("corrupt"))
	prepared, err = b.PrepareOpening(root, cells)
	if err != nil {
		t.Fatal(err)
	}
	if b.cache.stats().Entries != 2 {
		t.Fatal("different witness reused a cached preparation")
	}
	value, proof, err = prepared.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	if valid, _ := scheme.VerifyIndex(root, 0, value, proof); valid {
		t.Fatal("receiver accepted corrupt vector")
	}
	prepared, err = b.PrepareOpening(root, good)
	if err != nil {
		t.Fatal(err)
	}
	value, proof, err = prepared.Open(0)
	if err != nil {
		t.Fatal(err)
	}
	if valid, err := scheme.VerifyIndex(root, 0, value, proof); err != nil || !valid {
		t.Fatal("corrupt preparation contaminated valid cache entry")
	}
	if counter.verified != 0 || b.cache.stats().Hits != 1 {
		t.Fatalf("unexpected verification or cache reuse: %d, %+v", counter.verified, b.cache.stats())
	}
	if b.openings.stats().Hits != 1 {
		t.Fatalf("opening evidence reuse: %+v", b.openings.stats())
	}
	b.openings = newBoundedAuthCache(0)
	b.cache = newBoundedAuthCache(0)
	prepared, err = b.PrepareOpening(root, good)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := prepared.Open(0); err != nil {
		t.Fatal(err)
	}
	if counter.verified != 0 || b.cache.stats().Entries != 0 || b.cache.stats().Misses != 0 {
		t.Fatal("disabled cache performed admission work")
	}
}

func TestAuthenticationCacheZeroAndEviction(t *testing.T) {
	c := newBoundedAuthCache(150)
	c.put("a", []byte{1}, 1)
	c.put("b", []byte{2}, 1)
	if _, ok := c.get("a"); ok {
		t.Fatal("old entry was not evicted")
	}
	if _, ok := c.get("b"); !ok {
		t.Fatal("latest entry missing")
	}
	c = newBoundedAuthCache(0)
	c.put("x", nil, 0)
	if c.stats().Entries != 0 {
		t.Fatal("zero budget cached entry")
	}
}

type countingOpening struct {
	commitment.Opening
	calls int
}

func (o *countingOpening) Open(index uint64) (commitment.Cell, []byte, error) {
	o.calls++
	if index > 2 {
		return nil, nil, commitment.ErrInvalidCommitment
	}
	return commitment.Cell{byte(index)}, []byte{byte(index)}, nil
}

func TestOpeningResultsLRU(t *testing.T) {
	underlying := new(countingOpening)
	o := cachedOpening{Opening: underlying, cache: newBoundedAuthCache(320)}
	for i, index := range []uint64{0, 1, 0, 2, 0, 1} {
		cell, proof, err := o.Open(index)
		if err != nil || cell[0] != byte(index) || proof[0] != byte(index) {
			t.Fatalf("request %d returned %x, %x, %v", i, cell, proof, err)
		}
		cell[0], proof[0] = 99, 99
	}
	if underlying.calls != 4 || o.cache.stats().Entries != 2 {
		t.Fatalf("backend calls %d, cache %+v", underlying.calls, o.cache.stats())
	}
	for range 2 {
		if _, _, err := o.Open(3); err == nil {
			t.Fatal("invalid index accepted")
		}
	}
	if underlying.calls != 6 || o.cache.stats().Entries != 2 {
		t.Fatal("failed opening cached")
	}
}
