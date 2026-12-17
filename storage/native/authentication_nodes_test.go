package embedded

import (
	"path/filepath"
	"testing"

	"github.com/dewebprotocol/malt-client/node/observability"
	"github.com/dewebprotocol/malt-client/storage/kv/badger"
	"github.com/dewebprotocol/malt-core/auth/commitment/ipa"
	"github.com/dewebprotocol/malt-core/auth/coordinate"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/engine"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/dewebprotocol/malt-core/sdk/authentication"
)

// More than one internal vector and more than one ArcSet must survive a cold
// service restart. Cache hits and recovery must not conceal lost node records.
func TestPersistedAuthenticationNodesSurviveOtherNodesAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	scheme, err := ipa.NewCommitterScheme(ipa.ProfileDirect)
	if err != nil {
		t.Fatal(err)
	}
	open := func() *Service {
		db, err := badger.New(badger.WithPath(path))
		if err != nil {
			t.Fatal(err)
		}
		s, err := New("persisted-nodes", db, WithAuthenticationStorage(PersistAuth), WithAuthenticationCacheBytes(0), WithCommitmentBackend(maltcid.BackendKindIPA, scheme))
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		return s
	}
	s := open()
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	state := engine.State{Descriptor: maltcid.RootDescriptor{Layout: maltcid.List, DerivationProfile: uint8(derivation.Direct), Profile: maltcid.IPA256}}
	for i := uint64(0); i < 300; i++ {
		state.Entries = append(state.Entries, engine.Entry{Label: coordinate.EncodeIndex(i), Target: embeddedTestCID(t, string(coordinate.EncodeIndex(i)))})
	}
	root, err := s.BuildAuthentication(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"inner", "outer"} {
		root, err = s.BuildAuthentication(t.Context(), prefixFixture(label, root))
		if err != nil {
			t.Fatal(err)
		}
	}
	for restart := 0; restart < 2; restart++ {
		if restart != 0 {
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = nil
			s = open()
		}
		for _, index := range []uint64{0, 255, 299, 0} {
			q := protocol.AuthenticationRequest{Profile: protocol.AuthenticationPathProfile, Root: root.String(), Steps: [][]byte{[]byte("outer"), []byte("inner"), coordinate.EncodeIndex(index)}, Operation: "resolve"}
			phases := &cachePhaseCollector{}
			result, err := s.Authenticate(observability.WithObserver(t.Context(), phases), q)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := authentication.Verify(s.engine, q, result); !ok || err != nil {
				t.Fatalf("verify: %v %v", ok, err)
			}
			if result.Resolved != state.Entries[index].Target.String() {
				t.Fatal("wrong target")
			}
			if phases.count(observability.PhaseAuthenticationRecovery) != 0 || phases.count(observability.PhaseAuthenticationRebuild) != 0 {
				t.Fatalf("persisted nodes rebuilt after restart=%d index=%d", restart, index)
			}
			if phases.count(observability.PhaseAuthenticationNodeHit) != 0 || phases.count(observability.PhaseAuthenticationQueryHit) != 0 || phases.count(observability.PhaseAuthenticationPreparationHit) != 0 {
				t.Fatal("cache concealed durable-node reads")
			}
		}
	}
}
