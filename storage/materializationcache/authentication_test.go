package materializationcache

import (
	"bytes"
	"testing"

	cachebadger "github.com/dewebprotocol/malt-client/storage/kv/badger"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	nodesmemory "github.com/dewebprotocol/malt-core/auth/arcset/materializer/memory"
	"github.com/dewebprotocol/malt-core/auth/coordinate"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	cid "github.com/ipfs/go-cid"
)

func TestAuthenticationCachePreservesLongLabelAcrossRestart(t *testing.T) {
	backends := cacheTestBackends(t)
	profiles := engine.NewRegistry()
	if err := profiles.Register(backends[maltcid.BackendKindKZG].(engine.Profile)); err != nil {
		t.Fatal(err)
	}
	e := engine.New(profiles)
	label := bytes.Repeat([]byte("x"), 70<<10)
	target := cid.MustParse("bafkqaaa")
	nodes := nodesmemory.NewNodes()
	root, err := e.Build(t.Context(), engine.State{
		Descriptor: maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096},
		Entries:    []engine.Entry{{Label: label, Target: target}},
	}, nodes)
	if err != nil {
		t.Fatal(err)
	}
	// This label is valid in Core, including the actual proof and its target.
	result, err := e.Prove(t.Context(), root, label, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := e.Verify(root, label, result); err != nil || !ok || !result.Present || !result.Target.Equals(target) {
		t.Fatalf("uncached long-label proof: present=%v target=%s verified=%v err=%v", result.Present, result.Target, ok, err)
	}
	ref, _, err := maltcid.RootNode(root)
	if err != nil {
		t.Fatal(err)
	}
	cells, err := nodes.GetNode(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir()
	openCache := func() *Cache {
		t.Helper()
		store, err := cachebadger.New(cachebadger.WithPath(path))
		if err != nil {
			t.Fatal(err)
		}
		cache, err := New(t.Context(), store, Config{MemoryBytes: 1 << 20, DiskPayloadBytes: 1 << 20, WriteQueue: 4}, backends)
		if err != nil {
			_ = store.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cache.Close() })
		return cache
	}
	cache := openCache()
	source := &countingNodes{values: cells}
	for range 2 {
		result, err := e.Prove(t.Context(), root, label, cache.Wrap("long-label", source))
		if err != nil {
			t.Fatalf("cached long-label proof: %v", err)
		}
		if ok, err := e.Verify(root, label, result); err != nil || !ok || !result.Present || !result.Target.Equals(target) {
			t.Fatalf("cached long-label verification: %v", err)
		}
	}
	if source.calls() != 1 {
		t.Fatalf("long-label vector missed memory cache: calls=%d", source.calls())
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	cache = openCache()
	coldSource := &countingNodes{}
	result, err = e.Prove(t.Context(), root, label, cache.Wrap("long-label", coldSource))
	if err != nil {
		t.Fatalf("persisted long-label proof: %v", err)
	}
	if ok, err := e.Verify(root, label, result); err != nil || !ok || !result.Present || !result.Target.Equals(target) {
		t.Fatalf("persisted long-label verification: %v", err)
	}
	if coldSource.calls() != 0 {
		t.Fatalf("long-label vector missed disk cache: calls=%d", coldSource.calls())
	}
}

func TestAuthenticationCacheAcrossDerivationProfiles(t *testing.T) {
	backends := cacheTestBackends(t)
	profiles := engine.NewRegistry()
	scheme := backends[maltcid.BackendKindKZG].(engine.Profile)
	if err := profiles.Register(scheme); err != nil {
		t.Fatal(err)
	}
	e := engine.New(profiles)
	label := []byte("a/b")
	derived, err := derivation.Derive(derivation.SHA256, label)
	if err != nil {
		t.Fatal(err)
	}
	keyLabel := coordinate.EncodeKey(derived.Key)
	for _, empty := range []bool{false, true} {
		name := "different labels at the same coordinate"
		if empty {
			name = "identical empty nodes"
		}
		t.Run(name, func(t *testing.T) {
			nodes := nodesmemory.NewNodes()
			d := maltcid.RootDescriptor{Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096}
			state := engine.State{Descriptor: d}
			if !empty {
				state.Entries = []engine.Entry{{Label: label, Target: cid.MustParse("bafkqaaa")}}
			}
			root, err := e.Build(t.Context(), state, nodes)
			if err != nil {
				t.Fatal(err)
			}
			state.Descriptor.DerivationProfile = uint8(derivation.Direct)
			if !empty {
				state.Entries[0].Label = keyLabel
			}
			other, err := e.Build(t.Context(), state, nodes)
			if err != nil {
				t.Fatal(err)
			}
			ref, _, err := maltcid.RootNode(root)
			if err != nil {
				t.Fatal(err)
			}
			otherRef, _, err := maltcid.RootNode(other)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(ref.Commitment, otherRef.Commitment) != empty {
				t.Fatal("node identity does not bind original labels")
			}
			values, err := nodes.GetNode(t.Context(), ref)
			if err != nil {
				t.Fatal(err)
			}
			otherValues, err := nodes.GetNode(t.Context(), otherRef)
			if err != nil {
				t.Fatal(err)
			}
			source := &countingNodes{values: values}
			otherSource := &countingNodes{values: otherValues}
			cache, err := New(t.Context(), memory.New(), Config{MemoryBytes: 1 << 20, DiskPayloadBytes: 1 << 20, WriteQueue: 4}, backends)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cache.Close() })
			for range 2 {
				for _, q := range []struct {
					root   cid.Cid
					value  []byte
					source *countingNodes
				}{{root, label, source}, {other, keyLabel, otherSource}} {
					result, err := e.Prove(t.Context(), q.root, q.value, cache.Wrap("typed", q.source))
					if err != nil {
						t.Fatal(err)
					}
					if ok, err := e.Verify(q.root, q.value, result); err != nil || !ok {
						t.Fatal("cached proof", err)
					}
				}
			}
			wantOtherCalls := 1
			if empty {
				wantOtherCalls = 0
			}
			if root.Equals(other) || source.calls() != 1 || otherSource.calls() != wantOtherCalls {
				t.Fatalf("AA identity or node isolation lost: source=%d other=%d", source.calls(), otherSource.calls())
			}
		})
	}
}
