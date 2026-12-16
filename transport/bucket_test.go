package transport_test

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/nodeapi"
	client "github.com/dewebprotocol/malt-client/transport"
	"github.com/dewebprotocol/malt-core/maltcid"
)

func TestBucketClientScopesNativeRoutesAndAcceptsConflictResult(t *testing.T) {
	target := mustBlockCID(t, []byte("target"))
	root, wire := bindingFixture(t, maltcid.Map, []byte("docs"), target)
	baseText, err := root.StringOfBase('z') // base58btc instead of CID's default base32
	if err != nil {
		t.Fatal(err)
	}
	candidateText, err := target.StringOfBase('z')
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	var receivedPush client.BucketPushRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer tenant-secret" {
			t.Fatalf("Authorization = %q", got)
		}
		switch r.URL.Path {
		case "/v1/buckets/bkt_one/authentication/query":
			writeProofList(t, w, r, wire)
		case "/v1/buckets/bkt_one/head":
			_ = json.NewEncoder(w).Encode(client.BucketRef{
				BucketID: "bkt_one", Name: "main", Kind: "main", State: "open",
				CommitID: "cmt_one", Root: root.String(), Revision: 2, CreatedAt: now, UpdatedAt: now,
			})
		case "/v1/buckets/bkt_one/cas/" + target.String():
			switch r.Method {
			case http.MethodGet:
				_, _ = w.Write([]byte("target"))
			case http.MethodHead:
				w.WriteHeader(http.StatusNoContent)
			default:
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}
		case "/v1/buckets/bkt_one/signing-info":
			_ = json.NewEncoder(w).Encode(nodeapi.SigningInfo{Author: "alice", MergeKey: "test"})
		case "/v1/buckets/bkt_one/push":
			if name := r.Header.Get("X-Malt-Device-Name"); name != "Test Device" {
				t.Errorf("device name = %q", name)
			}
			if err := json.NewDecoder(r.Body).Decode(&receivedPush); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if receivedPush.PushID == "reused" {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "bucket push ID was already used for a different request"})
				return
			}
			w.WriteHeader(http.StatusConflict)
			branch := client.BucketRef{
				BucketID: "bkt_one", Name: "conflicts/alice/conflict_one", Kind: "conflict", State: "open",
				CommitID: receivedPush.SignedCommit.ID, Root: target.String(), Revision: 1, CreatedAt: now, UpdatedAt: now,
			}
			candidate := client.BucketCommit{
				CommitSignature: receivedPush.SignedCommit.CommitSignature, ID: receivedPush.SignedCommit.ID, BucketID: "bkt_one", Root: target.String(), Parents: []string{"cmt_one"},
				BaseRoot: root.String(), Author: "alice", CreatedAt: receivedPush.SignedCommit.CreatedAt,
			}
			_ = json.NewEncoder(w).Encode(client.BucketPushResult{
				Status:    "branched",
				Head:      client.BucketRef{BucketID: "bkt_one", Name: "main", Kind: "main", State: "open", CommitID: "cmt_one", Root: root.String(), Revision: 2, CreatedAt: now, UpdatedAt: now},
				Candidate: candidate,
				Commit:    candidate,
				Branch:    &branch, MergeBase: root.String(), Conflicts: []client.BucketConflict{{Coordinate: "docs/readme"}},
			})
		case "/v1/buckets/bkt_one/compat/merkledag/resolve":
			_, _ = w.Write([]byte(`{"profile":"merkledag.resolve/v0alpha1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	transport, err := client.New(client.Options{BaseURL: server.URL, TenantBearerToken: "tenant-secret", BucketID: "bkt_one", DeviceName: "Test Device", CommitKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := transport.Authenticate(t.Context(), testAuthenticationQuery(root, "docs"))
	if err != nil || resolved.Binding == nil || !resolved.Binding.Target.Equals(target) {
		t.Fatalf("resolve result=%#v err=%v", resolved, err)
	}
	if head, err := transport.BucketHead(t.Context()); err != nil || head.Revision != 2 {
		t.Fatalf("head=%#v err=%v", head, err)
	}
	if binding := transport.DatasetBinding(); binding != (nodeapi.DatasetBinding{DatasetID: "bkt_one", Branch: "main"}) {
		t.Fatalf("dataset binding = %#v", binding)
	}
	if head, err := transport.ObserveHead(t.Context()); err != nil || head.DatasetID != "bkt_one" || head.Revision != 2 {
		t.Fatalf("semantic head=%#v err=%v", head, err)
	}
	if data, err := transport.Get(t.Context(), target); err != nil || string(data) != "target" {
		t.Fatalf("Bucket CAS Get data=%q err=%v", data, err)
	}
	if present, err := transport.Has(t.Context(), target); err != nil || !present {
		t.Fatalf("Bucket CAS Has present=%v err=%v", present, err)
	}
	if response, err := transport.PostMerkleDAGResolve(t.Context(), []byte(`{"profile":"merkledag.resolve/v0alpha1"}`)); err != nil || len(response) == 0 {
		t.Fatalf("Bucket Merkle DAG resolve response=%q err=%v", response, err)
	}
	result, err := transport.PushBucket(t.Context(), client.BucketPushRequest{
		PushID: "push_one", BaseCommit: "cmt_one", BaseRoot: baseText, CandidateRoot: candidateText, BaseRevision: 2,
	})
	if err != nil || result.Status != "branched" || result.Branch == nil || result.Conflicts[0].Coordinate != "docs/readme" {
		t.Fatalf("push result=%#v err=%v", result, err)
	}
	if receivedPush.BaseRevision != 2 || receivedPush.BaseRoot != root.String() || receivedPush.CandidateRoot != target.String() {
		t.Fatalf("push request was not canonicalized: %#v", receivedPush)
	}
	capabilityResult, err := transport.ApplyCandidate(t.Context(), nodeapi.ApplyRequest{
		OperationID: "capability-push", BaseCommit: "cmt_one", BaseRoot: baseText,
		CandidateRoot: candidateText, BaseRevision: 2,
	})
	if err != nil || capabilityResult.Status != "branched" || capabilityResult.Branch == nil || capabilityResult.Branch.DatasetID != "bkt_one" {
		t.Fatalf("capability apply result=%#v err=%v", capabilityResult, err)
	}
	_, err = transport.PushBucket(t.Context(), client.BucketPushRequest{
		PushID: "reused", BaseCommit: "cmt_one", BaseRoot: root.String(), CandidateRoot: target.String(), BaseRevision: 2,
	})
	var apiErr *client.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || !strings.Contains(apiErr.Message, "already used") {
		t.Fatalf("push ID conflict error = %T %v", err, err)
	}
}

func TestBucketClientPreservesAndStrictlyValidatesLayout(t *testing.T) {
	valid := client.Bucket{
		ID: "bkt_one", TenantID: "tenant_one", Name: "One", State: "active",
		Role: "owner", CreatedBy: "alice", Layout: client.BucketLayoutFlatV1,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/buckets":
			_ = json.NewEncoder(w).Encode(map[string]any{"buckets": []client.Bucket{
				valid,
				{
					ID: "bkt_two", TenantID: "tenant_one", Name: "Two", State: "active",
					Role: "reader", CreatedBy: "alice", Layout: client.BucketLayoutRootedV1,
				},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/buckets/bkt_one":
			_ = json.NewEncoder(w).Encode(valid)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/buckets":
			var request map[string]string
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["layout"] != "flat-v1" {
				t.Errorf("default layout=%q err=%v", request["layout"], err)
			}
			_ = json.NewEncoder(w).Encode(valid)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	transport, err := client.New(client.Options{
		BaseURL: server.URL, TenantBearerToken: "tenant-secret", BucketID: "bkt_one",
	})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := transport.ListBuckets(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].Layout != client.BucketLayoutFlatV1 || listed[1].Layout != client.BucketLayoutRootedV1 {
		t.Fatalf("listed Buckets = %#v", listed)
	}
	selected, err := transport.GetBucket(t.Context())
	if err != nil || selected.Layout != client.BucketLayoutFlatV1 {
		t.Fatalf("selected Bucket = %#v, err = %v", selected, err)
	}
	created, err := transport.CreateBucket(t.Context(), "One")
	if err != nil || created.Layout != client.BucketLayoutFlatV1 {
		t.Fatalf("created Bucket = %#v, err = %v", created, err)
	}

	for _, layout := range []any{"", "flat", "hybrid-v1", "future-v2", nil} {
		t.Run(fmt.Sprint(layout), func(t *testing.T) {
			invalidServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				value := map[string]any{
					"id": "bkt_one", "tenant_id": "tenant_one", "name": "One",
					"state": "active", "role": "owner", "created_by": "alice",
				}
				if layout != nil {
					value["layout"] = layout
				}
				_ = json.NewEncoder(w).Encode(value)
			}))
			defer invalidServer.Close()
			invalid, err := client.New(client.Options{
				BaseURL: invalidServer.URL, TenantBearerToken: "tenant-secret", BucketID: "bkt_one",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := invalid.GetBucket(t.Context()); err == nil || !strings.Contains(err.Error(), "unsupported layout") {
				t.Fatalf("GetBucket layout %v error = %v", layout, err)
			}
		})
	}
}

func TestBucketClientRejectsSelectedBucketIdentityMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.Bucket{
			ID: "bkt_other", TenantID: "tenant_one", Name: "Other", State: "active",
			Role: "owner", CreatedBy: "alice", Layout: client.BucketLayoutFlatV1,
		})
	}))
	defer server.Close()
	transport, err := client.New(client.Options{
		BaseURL: server.URL, TenantBearerToken: "tenant-secret", BucketID: "bkt_one",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.GetBucket(t.Context()); err == nil || !strings.Contains(err.Error(), "want") {
		t.Fatalf("GetBucket identity mismatch error = %v", err)
	}
}

func TestBucketHeadRejectsNonMainRef(t *testing.T) {
	root := testAuthenticationRoot(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.BucketRef{
			BucketID: "bkt_one", Name: "heads/other", Kind: "explicit", State: "open",
			CommitID: "opaque-version", Root: root.String(), Revision: 1,
		})
	}))
	defer server.Close()

	transport, err := client.New(client.Options{BaseURL: server.URL, TenantBearerToken: "tenant-secret", BucketID: "bkt_one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.BucketHead(t.Context()); err == nil || !strings.Contains(err.Error(), "main head") {
		t.Fatalf("BucketHead error = %v", err)
	}
}

func TestBucketClientBindsHeadAndPushToExplicitBranch(t *testing.T) {
	for _, branch := range []struct{ selector, canonical, ref string }{
		{"heads/team/photos", "team/photos", "heads/team/photos"},
		{"heads/heads/topic", "heads/heads/topic", "heads/heads/topic"},
		{"heads/heads/heads/topic", "heads/heads/heads/topic", "heads/heads/heads/topic"},
	} {
		t.Run(branch.selector, func(t *testing.T) {
			candidateRoot := mustBlockCID(t, []byte("candidate"))
			now := time.Now().UTC()
			var request client.BucketPushRequest
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/buckets/bkt_one/head":
					if r.URL.Query().Get("branch") != branch.canonical {
						t.Fatalf("branch query = %q", r.URL.RawQuery)
					}
					_ = json.NewEncoder(w).Encode(client.BucketRef{
						BucketID: "bkt_one", Name: branch.ref, Kind: "explicit", State: "open",
						Revision: 0, CreatedAt: now, UpdatedAt: now,
					})
				case "/v1/buckets/bkt_one/signing-info":
					_ = json.NewEncoder(w).Encode(nodeapi.SigningInfo{Author: "alice", MergeKey: "test"})
				case "/v1/buckets/bkt_one/push":
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Fatal(err)
					}
					w.WriteHeader(http.StatusCreated)
					candidate := client.BucketCommit{
						CommitSignature: request.SignedCommit.CommitSignature, ID: request.SignedCommit.ID, BucketID: "bkt_one", Root: candidateRoot.String(),
						Author: "alice", CreatedAt: request.SignedCommit.CreatedAt,
					}
					_ = json.NewEncoder(w).Encode(client.BucketPushResult{
						Status: "fast_forward",
						Head: client.BucketRef{
							BucketID: "bkt_one", Name: branch.ref, Kind: "explicit", State: "open",
							CommitID: candidate.ID, Root: candidate.Root, Revision: 1, CreatedAt: now, UpdatedAt: now,
						},
						Candidate: candidate, Commit: candidate,
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			transport, err := client.New(client.Options{
				BaseURL: server.URL, TenantBearerToken: "tenant-secret",
				BucketID: "bkt_one", BucketBranch: branch.selector,
			})
			if err != nil {
				t.Fatal(err)
			}
			if head, err := transport.BucketHead(t.Context()); err != nil || head.Name != branch.ref {
				t.Fatalf("branch head=%#v err=%v", head, err)
			}
			result, err := transport.PushBucket(t.Context(), client.BucketPushRequest{
				PushID: "branch-push", CandidateRoot: candidateRoot.String(),
			})
			if err != nil || result.Head.Name != branch.ref {
				t.Fatalf("branch push=%#v err=%v", result, err)
			}
			if request.Branch != branch.canonical {
				t.Fatalf("push branch = %q", request.Branch)
			}
		})
	}
}

func TestCreateBucketBranchCanonicalizesHierarchicalName(t *testing.T) {
	for _, branch := range []struct{ selector, canonical, ref string }{
		{" heads/team/photos ", "team/photos", "heads/team/photos"},
		{"heads/heads/topic", "heads/heads/topic", "heads/heads/topic"},
		{"heads/heads/heads/topic", "heads/heads/heads/topic", "heads/heads/heads/topic"},
	} {
		t.Run(branch.selector, func(t *testing.T) {
			now := time.Now().UTC()
			var request struct {
				Name string `json:"name"`
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/buckets/bkt_one/branches" || r.Method != http.MethodPost {
					http.NotFound(w, r)
					return
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Fatal(err)
				}
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(client.BucketRef{
					BucketID: "bkt_one", Name: branch.ref, Kind: "explicit", State: "open",
					CreatedAt: now, UpdatedAt: now,
				})
			}))
			defer server.Close()

			transport, err := client.New(client.Options{
				BaseURL: server.URL, TenantBearerToken: "tenant-secret", BucketID: "bkt_one",
			})
			if err != nil {
				t.Fatal(err)
			}
			value, err := transport.CreateBucketBranch(t.Context(), branch.selector, "")
			if err != nil {
				t.Fatal(err)
			}
			if request.Name != branch.canonical || value.Name != branch.ref {
				t.Fatalf("request=%#v branch=%#v", request, value)
			}
		})
	}
}

func TestBucketPushRejectsUnboundGatewayResults(t *testing.T) {
	baseRoot := mustBlockCID(t, []byte("base"))
	candidateRoot := mustBlockCID(t, []byte("candidate"))
	mergedRoot := mustBlockCID(t, []byte("merged"))
	now := time.Now().UTC()
	request := client.BucketPushRequest{
		PushID: "push_one", BaseCommit: "opaque-base", BaseRoot: baseRoot.String(), CandidateRoot: candidateRoot.String(), BaseRevision: 1,
	}
	candidate := client.BucketCommit{
		ID: "opaque-candidate", BucketID: "bkt_one", Root: candidateRoot.String(), Parents: []string{"opaque-base"},
		BaseRoot: baseRoot.String(), Author: "alice", CreatedAt: now,
	}
	fastForwardHead := client.BucketRef{
		BucketID: "bkt_one", Name: "main", Kind: "main", State: "open", CommitID: candidate.ID,
		Root: candidate.Root, Revision: 2, CreatedAt: now, UpdatedAt: now,
	}
	merged := client.BucketCommit{
		ID: "opaque-merge", BucketID: "bkt_one", Root: mergedRoot.String(), Parents: []string{"opaque-remote", candidate.ID},
		BaseRoot: mustBlockCID(t, []byte("remote")).String(), Author: "alice", CreatedAt: now,
	}
	mergedHead := fastForwardHead
	mergedHead.CommitID, mergedHead.Root = merged.ID, merged.Root
	conflictBranch := fastForwardHead
	conflictBranch.Name, conflictBranch.Kind, conflictBranch.Revision = "conflicts/alice/one", "conflict", 1

	tests := []struct {
		name   string
		status int
		value  client.BucketPushResult
	}{
		{
			name: "fast-forward head points elsewhere", status: http.StatusCreated,
			value: client.BucketPushResult{Status: "fast_forward", Head: func() client.BucketRef {
				value := fastForwardHead
				value.CommitID = "another-version"
				return value
			}(), Candidate: candidate, Commit: candidate},
		},
		{
			name: "fast-forward omits candidate", status: http.StatusCreated,
			value: client.BucketPushResult{Status: "fast_forward", Head: fastForwardHead, Commit: candidate},
		},
		{
			name: "merge omits candidate parent", status: http.StatusCreated,
			value: client.BucketPushResult{Status: "merged", Head: mergedHead, Candidate: candidate, Commit: func() client.BucketCommit {
				value := merged
				value.Parents = []string{"opaque-remote", "another-candidate"}
				return value
			}(), MergeBase: baseRoot.String()},
		},
		{
			name: "conflict branch points elsewhere", status: http.StatusConflict,
			value: client.BucketPushResult{Status: "branched", Head: fastForwardHead, Candidate: candidate, Commit: candidate, Branch: func() *client.BucketRef {
				value := conflictBranch
				value.CommitID = "another-version"
				return &value
			}()},
		},
		{
			name: "branched status uses created response", status: http.StatusCreated,
			value: client.BucketPushResult{Status: "branched", Head: fastForwardHead, Candidate: candidate, Commit: candidate, Branch: &conflictBranch},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/signing-info") {
					_ = json.NewEncoder(w).Encode(nodeapi.SigningInfo{Author: "alice", MergeKey: "test"})
					return
				}
				w.WriteHeader(test.status)
				_ = json.NewEncoder(w).Encode(test.value)
			}))
			defer server.Close()
			transport, err := client.New(client.Options{BaseURL: server.URL, TenantBearerToken: "tenant-secret", BucketID: "bkt_one"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := transport.PushBucket(t.Context(), request); err == nil {
				t.Fatal("PushBucket accepted an unbound Gateway result")
			}
		})
	}
}

func TestBucketOptionsRequireTokenAndSecureRemoteTransport(t *testing.T) {
	if _, err := client.New(client.Options{BaseURL: "https://gateway.example", BucketID: "bkt_one"}); err == nil {
		t.Fatal("client accepted a Bucket without a tenant token")
	}
	if _, err := client.New(client.Options{BaseURL: "http://gateway.example", TenantBearerToken: "secret", BucketID: "bkt_one"}); err == nil {
		t.Fatal("client accepted a tenant token over non-loopback HTTP")
	}
}

func TestCreateBucketWithLayoutBindsRequestedLayout(t *testing.T) {
	layout := client.BucketLayoutRootedV1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]string
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if request["layout"] != "rooted-v1" {
			t.Errorf("layout=%q", request["layout"])
		}
		_ = json.NewEncoder(w).Encode(client.Bucket{ID: "bkt_one", TenantID: "tenant_one", Name: "One", State: "active", Role: "owner", CreatedBy: "alice", Layout: layout})
	}))
	defer server.Close()
	remote, err := client.New(client.Options{BaseURL: server.URL, TenantBearerToken: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = remote.CreateBucketWithLayout(t.Context(), "One", "hybrid-v1"); err == nil {
		t.Fatal("accepted unsupported Bucket layout")
	}
	if _, err = remote.CreateBucketWithLayout(t.Context(), "One", client.BucketLayoutRootedV1); err != nil {
		t.Fatal(err)
	}
	layout = client.BucketLayoutFlatV1
	if _, err = remote.CreateBucketWithLayout(t.Context(), "One", client.BucketLayoutRootedV1); err == nil {
		t.Fatal("accepted substituted layout")
	}
}
