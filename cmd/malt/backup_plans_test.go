package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	clientbackup "github.com/dewebprotocol/malt-client/application/backup"
	clientconfig "github.com/dewebprotocol/malt-client/internal/config"
	gatewayclient "github.com/dewebprotocol/malt-client/transport"
	truststore "github.com/dewebprotocol/malt-client/trust"
)

func TestEnsureBucketBranchRecognizesNestedHeadsName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/buckets/bkt_one/branches" {
			t.Errorf("unexpected branch request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"branches": []gatewayclient.BucketRef{
			{BucketID: "bkt_one", Name: "heads/heads/topic", Kind: "explicit", State: "open"},
		}})
	}))
	defer server.Close()
	client, err := gatewayclient.New(gatewayclient.Options{BaseURL: server.URL, BucketID: "bkt_one", TenantBearerToken: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureBucketBranch(t.Context(), client, "heads/heads/topic", true, false); err != nil {
		t.Fatalf("existing nested branch was not recognized: %v", err)
	}
	if err := ensureBucketBranch(t.Context(), client, "topic", false, false); err == nil {
		t.Fatal("nested branch was mistaken for its sibling")
	}
}

func TestResolveBackupBindingSourcePreservesWhitespace(t *testing.T) {
	parent := t.TempDir()
	spaced := filepath.Join(parent, "notes ")
	plain := filepath.Join(parent, "notes")
	got, err := resolveBackupBindingSource(spaced)
	if err != nil {
		t.Fatal(err)
	}
	if got != spaced || got == plain {
		t.Fatalf("resolved source = %q, want exact %q", got, spaced)
	}
}

func TestPrepareSyncRetryAcceptsEveryObservedPlanRootInOneRound(t *testing.T) {
	root := t.TempDir()
	cfg, err := clientconfig.Default()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Gateway.BaseURL = "https://gateway.example"
	cfg.Gateway.CredentialPath = filepath.Join(root, "device.json")
	cfg.Daemon.SocketPath = filepath.Join(root, "daemon.sock")
	cfg.Daemon.StatePath = filepath.Join(root, "roots.json")
	cfg.Workspace.StatePath = filepath.Join(root, "workspace.json")
	cfg.Backup.KeyringPath = filepath.Join(root, "keys.json")
	cfg.Backup.HistoryDir = filepath.Join(root, "history")
	cfg.Backup.PlansPath = filepath.Join(root, "plans.json")
	configPath := filepath.Join(root, "config.json")
	if err := clientconfig.Write(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	previousConfig := cfgFile
	cfgFile = configPath
	defer func() { cfgFile = previousConfig }()

	observedRoot := mustParseCID(t, "bafkqaaa").String()
	store, _, err := openTrustStore()
	if err != nil {
		t.Fatal(err)
	}
	result := &clientbackup.BatchResult{Operation: "sync"}
	for index := 0; index < 5; index++ {
		alias := fmt.Sprintf("backup:bucket-%d:main", index)
		if _, err := store.ObserveHead(alias, truststore.ObservedHead{
			Source: cfg.GatewayBaseURL(), DatasetID: fmt.Sprintf("bucket-%d", index), Branch: "main",
			CommitID: fmt.Sprintf("commit-%d", index), Root: observedRoot, Revision: 1,
		}); err != nil {
			t.Fatal(err)
		}
		result.Failures = append(result.Failures, clientbackup.PlanFailure{
			PlanID: fmt.Sprintf("id-%d", index), PlanName: fmt.Sprintf("plan-%d", index), TrustAlias: alias,
			ObservedRoot: observedRoot,
		})
	}
	request := clientbackup.PlanRequest{}
	confirmations := 0
	retry, err := prepareSyncRetryWithConfirm(rootCmd, &request, result, func(string) (bool, error) {
		confirmations++
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !retry || confirmations != len(result.Failures) {
		t.Fatalf("retry=%v confirmations=%d, want true/%d", retry, confirmations, len(result.Failures))
	}
	if !reflect.DeepEqual(request.Plans, []string{"id-0", "id-1", "id-2", "id-3", "id-4"}) {
		t.Fatalf("wrong plans after trust confirmation: %v", request.Plans)
	}
	records, err := store.ListStates()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != len(result.Failures) {
		t.Fatalf("trusted roots=%d, want %d", len(records), len(result.Failures))
	}
}

func TestPrepareSyncRetryAcceptsLocallyVerifiedCandidateThroughCandidatePolicy(t *testing.T) {
	root := t.TempDir()
	cfg, err := clientconfig.Default()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Gateway.BaseURL = "https://gateway.example"
	cfg.Daemon.SocketPath = filepath.Join(root, "daemon.sock")
	cfg.Daemon.StatePath = filepath.Join(root, "roots.json")
	cfg.Workspace.StatePath = filepath.Join(root, "workspace.json")
	cfg.Backup.KeyringPath = filepath.Join(root, "keys.json")
	cfg.Backup.HistoryDir = filepath.Join(root, "history")
	cfg.Backup.PlansPath = filepath.Join(root, "plans.json")
	configPath := filepath.Join(root, "config.json")
	if err := clientconfig.Write(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	previousConfig := cfgFile
	cfgFile = configPath
	defer func() { cfgFile = previousConfig }()

	alias := "backup:bucket:main"
	candidate := mustParseCID(t, "bafkqaaa").String()
	store, _, err := openTrustStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddCandidate(alias, candidate, "", "local-backup"); err != nil {
		t.Fatal(err)
	}
	request := clientbackup.PlanRequest{
		Plans: []string{"docs", "other"}, ExpectedConflicts: map[string]string{"docs": "X", "other": "Y"},
	}
	result := &clientbackup.BatchResult{
		Operation: "sync", Runs: []clientbackup.PlanRun{{PlanID: "other"}},
		Failures: []clientbackup.PlanFailure{{
			PlanID: "docs", PlanName: "plan", TrustAlias: alias, ObservedRoot: candidate, CandidateRecorded: true,
		}},
	}
	prompt := ""
	retry, err := prepareSyncRetryWithConfirm(rootCmd, &request, result, func(value string) (bool, error) {
		prompt = value
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !retry || !strings.Contains(prompt, "locally verified candidate") {
		t.Fatalf("candidate retry=%v prompt=%q", retry, prompt)
	}
	if !reflect.DeepEqual(request.Plans, []string{"docs"}) || request.ExpectedConflicts != nil || request.MergeConflicts {
		t.Fatalf("replayed a merge while retrying after trust approval: %+v", request)
	}
	record, err := store.GetState(alias)
	if err != nil {
		t.Fatal(err)
	}
	if record.Accepted.Root != candidate {
		t.Fatalf("accepted candidate root = %q", record.Accepted.Root)
	}
}

func TestPrepareSyncRetryConfirmsOnlyVersionedConflicts(t *testing.T) {
	request := clientbackup.PlanRequest{Plans: []string{"mirror", "one", "two", "other"}}
	result := &clientbackup.BatchResult{
		Operation: "sync",
		Runs:      []clientbackup.PlanRun{{PlanID: "mirror"}},
		Failures: []clientbackup.PlanFailure{
			{PlanID: "id-1", PlanName: "one", MergeAvailable: true, ConflictBranch: "conflicts/one", ConflictVersion: "X"},
			{PlanID: "id-2", PlanName: "two", MergeAvailable: true, ConflictBranch: "conflicts/two", ConflictVersion: "Y"},
			{PlanID: "other", PlanName: "other", MergeAvailable: true, ConflictBranch: "conflicts/other"},
		},
	}
	confirmations := 0
	retry, err := prepareSyncRetryWithConfirm(rootCmd, &request, result, func(prompt string) (bool, error) {
		if strings.Contains(prompt, "other") || strings.Contains(prompt, "mirror") {
			t.Fatalf("unrelated plan in prompt: %s", prompt)
		}
		confirmations++
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !retry || request.MergeConflicts || confirmations != 1 ||
		!reflect.DeepEqual(request.Plans, []string{"id-1", "id-2"}) ||
		!reflect.DeepEqual(request.ExpectedConflicts, map[string]string{"id-1": "X", "id-2": "Y"}) {
		t.Fatalf("retry=%v request=%+v confirmations=%d", retry, request, confirmations)
	}
}
