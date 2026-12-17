package main

import (
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-core/derivation"
	"github.com/dewebprotocol/malt-core/maltcid"
)

type archiveHTTP func(*http.Request) (*http.Response, error)

func (f archiveHTTP) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestArchiveCLIRequiresPinnedRootAndOnlyReadsSelectedBranch(t *testing.T) {
	root, err := maltcid.NewRoot(maltcid.RootDescriptor{
		Layout: maltcid.Map, DerivationProfile: uint8(derivation.SHA256), Profile: maltcid.KZG4096,
	}, make([]byte, maltcid.KZGCommitmentSize))
	if err != nil {
		t.Fatal(err)
	}
	previous, transport := cfgFile, http.DefaultTransport
	defer func() { cfgFile = previous; http.DefaultTransport = transport }()
	cfgFile = filepath.Join(t.TempDir(), "config.json")
	if err := config.Write(cfgFile, &config.Config{
		Gateway: config.GatewayConfig{BaseURL: "https://example.test", APIKey: "test"},
	}); err != nil {
		t.Fatal(err)
	}
	var requests []string
	http.DefaultTransport = archiveHTTP(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req.Method+" "+req.URL.RequestURI())
		data := `{"buckets":[{"id":"bkt_a","name":"Documents","tenant_id":"demo","role":"reader","layout":"rooted-v1"}]}`
		if req.URL.Path == "/v1/buckets/bkt_a/head" {
			data = `{"bucket_id":"bkt_a","name":"heads/docs","kind":"explicit","state":"open","revision":0}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
	})
	run := func(args ...string) error {
		cmd := newArchiveCommand()
		cmd.SetArgs(args)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		return cmd.ExecuteContext(t.Context())
	}
	directory := t.TempDir()
	if err := run("--bucket", "Documents", directory); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("missing Root: %v", err)
	}
	if err := run("--root", root.String(), "--branch", "docs", "plan", directory); err == nil {
		t.Fatal("accepted a branch override on an existing plan")
	}
	if err := run("--root", root.String(), "--bucket", "Documents", "--branch", "docs", "--unixfs", directory); err == nil || !strings.Contains(err.Error(), "differs from") {
		t.Fatalf("unexpected Head mismatch result: %v", err)
	}
	if got := strings.Join(requests, ","); got != "GET /v1/buckets,GET /v1/buckets/bkt_a/head?branch=docs" {
		t.Fatalf("unexpected requests: %s", got)
	}
}
