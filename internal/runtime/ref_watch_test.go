package runtime

import (
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/transport"
)

type refRoundTrip struct{}

func (refRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"default_branch":"main","revision":2,"branches":[{"bucket_id":"docs","name":"main","kind":"main","state":"open","revision":0}]}`))}, nil
}

func TestPlanRefWatchCoalescesAndIsolatesGatewayChanges(t *testing.T) {
	cfg := &config.Config{Gateway: config.GatewayConfig{BaseURL: "https://node.test"}}
	cfg.Workspace.StatePath = filepath.Join(t.TempDir(), "state.json")
	w := &PlanRefWatch{gateway: cfg.Gateway, statePath: cfg.Workspace.StatePath}
	if !w.Matches(cfg) || w.Take() {
		t.Fatal("empty watch woke up")
	}
	c, err := transport.New(transport.Options{BaseURL: cfg.Gateway.BaseURL, TenantBearerToken: "token", BucketID: "docs", HTTPClient: &http.Client{Transport: refRoundTrip{}}})
	if err != nil {
		t.Fatal(err)
	}
	w.hint.Store(&refHint{c, 1})
	w.hint.Store(&refHint{c, 2})
	if !w.Take() || w.Take() {
		t.Fatal("notifications were lost or repeated")
	}
	s, err := bucketsync.OpenRemote(w.statePath, c, "docs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Observe(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.hint.Store(&refHint{c, 2})
	if w.Take() {
		t.Fatal("already observed revision woke up scheduler")
	}
	w.hint.Store(&refHint{c, 3})
	if !w.Take() {
		t.Fatal("missed remote event")
	}
	cfg.Gateway.BaseURL = "https://second.test"
	if w.Matches(cfg) {
		t.Fatal("kept the first gateway subscription")
	}
}
