package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/dewebprotocol/malt-client/internal/bucketbranch"
	"github.com/dewebprotocol/malt-client/internal/strictjson"
	"github.com/dewebprotocol/malt-client/nodeapi"
	cid "github.com/ipfs/go-cid"
)

type Identity struct {
	TenantID     string `json:"tenant_id"`
	PrincipalID  string `json:"principal_id"`
	CredentialID string `json:"credential_id"`
}

type BucketLayout string

type BucketEncryption string

const (
	BucketLayoutRootedV1 BucketLayout     = "rooted-v1"
	BucketLayoutFlatV1   BucketLayout     = "flat-v1"
	BucketEncryptionE2EE BucketEncryption = "e2ee"
)

// A missing encryption field is ordinary UnixFS. An explicit null is not
// a valid format selection and must not silently disable encryption.
func (e *BucketEncryption) UnmarshalJSON(data []byte) error {
	var value *string
	if err := json.Unmarshal(data, &value); err != nil || value == nil {
		return fmt.Errorf("Bucket encryption must be a string")
	}
	*e = BucketEncryption(*value)
	return nil
}

// BucketFormat is the immutable content policy selected at Bucket creation.
type BucketFormat struct {
	Layout     BucketLayout
	Encryption BucketEncryption
}

func (f BucketFormat) validate() error {
	if f.Layout != BucketLayoutFlatV1 && f.Layout != BucketLayoutRootedV1 {
		return fmt.Errorf("unsupported layout %q", f.Layout)
	}
	switch f.Encryption {
	case "":
	case BucketEncryptionE2EE:
		if f.Layout != BucketLayoutFlatV1 {
			return fmt.Errorf("end-to-end encryption requires the flat-v1 Bucket layout")
		}
	default:
		return fmt.Errorf("unsupported Bucket encryption %q", f.Encryption)
	}
	return nil
}

type Bucket struct {
	InlineRaw  bool             `json:"inline_raw,omitempty"`
	ID         string           `json:"id"`
	TenantID   string           `json:"tenant_id"`
	Name       string           `json:"name"`
	State      string           `json:"state"`
	Role       string           `json:"role"`
	CreatedBy  string           `json:"created_by"`
	Layout     BucketLayout     `json:"layout"`
	Encryption BucketEncryption `json:"encryption,omitempty"`
	CreatedAt  time.Time        `json:"created_at"`
	UpdatedAt  time.Time        `json:"updated_at"`
}

func (b Bucket) Format() BucketFormat {
	return BucketFormat{Layout: b.Layout, Encryption: b.Encryption}
}

// Ignore unrelated service metadata, but reject ambiguous identity or format
// fields. encoding/json would otherwise accept a last-key-wins downgrade.
func (b *Bucket) UnmarshalJSON(data []byte) error {
	if err := strictjson.RejectDuplicateKeys(data); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for key := range fields {
		for _, expected := range []string{"id", "tenant_id", "role", "state", "layout", "encryption", "inline_raw"} {
			if key != expected && strings.EqualFold(key, expected) {
				return fmt.Errorf("noncanonical Bucket field %q", key)
			}
		}
	}
	type wire Bucket
	var decoded wire
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.InlineRaw && decoded.Encryption != "" {
		return fmt.Errorf("encrypted Buckets cannot advertise inline raw files")
	}
	if raw, ok := fields["inline_raw"]; ok && string(raw) != "true" && string(raw) != "false" {
		return fmt.Errorf("invalid inline_raw capability")
	}
	*b = Bucket(decoded)
	return nil
}

// Check once per operation-scoped client, before the first authenticated
// data request. Opening a local workspace must remain possible offline.
type bucketFormatGuard struct {
	mu           sync.Mutex
	expected     BucketFormat
	metadataPath string
	checked      bool
}

func (g *bucketFormatGuard) check(c *Client, req *http.Request) error {
	if g == nil || (req.Method == http.MethodGet && req.URL.Path == g.metadataPath) {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.checked {
		if _, err := c.GetBucket(req.Context()); err != nil {
			return fmt.Errorf("verify bound Bucket format: %w", err)
		}
		g.checked = true
	}
	return nil
}

type BucketRef struct {
	BucketID  string    `json:"bucket_id"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	State     string    `json:"state"`
	CommitID  string    `json:"commit_id,omitempty"`
	Root      string    `json:"root,omitempty"`
	Revision  uint64    `json:"revision"`
	CreatedBy string    `json:"created_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type BucketCommit struct {
	nodeapi.CommitSignature
	ID           string    `json:"id"`
	BucketID     string    `json:"bucket_id"`
	Root         string    `json:"root"`
	Parents      []string  `json:"parents,omitempty"`
	BaseRoot     string    `json:"base_root,omitempty"`
	Author       string    `json:"author"`
	Credential   string    `json:"credential,omitempty"`
	ChangeSetCID string    `json:"change_set_cid,omitempty"`
	Message      string    `json:"message,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

type BucketConflict struct {
	Coordinate string `json:"coordinate"`
	Base       string `json:"base,omitempty"`
	Local      string `json:"local,omitempty"`
	Remote     string `json:"remote,omitempty"`
}

type BucketPushRequest struct {
	SignedCommit  *nodeapi.Commit `json:"signed_commit,omitempty"`
	PushID        string          `json:"push_id"`
	Branch        string          `json:"branch,omitempty"`
	BaseCommit    string          `json:"base_commit,omitempty"`
	BaseRoot      string          `json:"base_root,omitempty"`
	CandidateRoot string          `json:"candidate_root"`
	BaseRevision  uint64          `json:"base_revision"`
	ChangeSetCID  string          `json:"change_set_cid,omitempty"`
	Message       string          `json:"message,omitempty"`
	MergePolicy   string          `json:"merge_policy,omitempty"`
}

type BucketPushResult struct {
	BucketHead *nodeapi.RefSnapshot `json:"bucket_head,omitempty"`
	Status     string               `json:"status"`
	Head       BucketRef            `json:"head"`
	Candidate  BucketCommit         `json:"candidate"`
	Commit     BucketCommit         `json:"commit"`
	Branch     *BucketRef           `json:"branch,omitempty"`
	MergeBase  string               `json:"merge_base,omitempty"`
	Conflicts  []BucketConflict     `json:"conflicts,omitempty"`
}

func (c *Client) SelectedBucket() string {
	if c == nil {
		return ""
	}
	return c.bucketID
}

func (c *Client) SelectedBucketBranch() string {
	if c == nil || c.bucketBranch == "" {
		return "main"
	}
	return c.bucketBranch
}

func (c *Client) Me(ctx context.Context) (*Identity, error) {
	var result Identity
	if err := c.doTenant(ctx, http.MethodGet, "/v1/me", nil, &result); err != nil {
		return nil, err
	}
	if result.TenantID == "" || result.PrincipalID == "" || result.CredentialID == "" {
		return nil, fmt.Errorf("gateway returned an invalid tenant identity")
	}
	return &result, nil
}

func (c *Client) ListBuckets(ctx context.Context) ([]Bucket, error) {
	var response struct {
		Buckets []Bucket `json:"buckets"`
	}
	if err := c.doTenant(ctx, http.MethodGet, "/v1/buckets", nil, &response); err != nil {
		return nil, err
	}
	for i, value := range response.Buckets {
		if err := validateBucket(value); err != nil {
			return nil, fmt.Errorf("gateway returned invalid Bucket at index %d: %w", i, err)
		}
	}
	return response.Buckets, nil
}

func (c *Client) CreateBucket(ctx context.Context, name string) (*Bucket, error) {
	return c.CreateBucketWithLayout(ctx, name, "")
}

// CreateBucketWithLayout requests Flat when no application layout is selected.
func (c *Client) CreateBucketWithLayout(ctx context.Context, name string, layout BucketLayout) (*Bucket, error) {
	return c.CreateBucketWithFormat(ctx, name, BucketFormat{Layout: layout})
}

// CreateBucketWithFormat defaults to an unencrypted Flat UnixFS Bucket.
func (c *Client) CreateBucketWithFormat(ctx context.Context, name string, format BucketFormat) (*Bucket, error) {
	if format.Layout == "" {
		format.Layout = BucketLayoutFlatV1
	}
	if err := format.validate(); err != nil {
		return nil, err
	}
	request := map[string]string{"name": name, "layout": string(format.Layout)}
	if format.Encryption != "" {
		request["encryption"] = string(format.Encryption)
	}
	var result Bucket
	if err := c.doTenant(ctx, http.MethodPost, "/v1/buckets", request, &result); err != nil {
		return nil, err
	}
	if err := validateBucket(result); err != nil {
		return nil, fmt.Errorf("gateway returned an invalid Bucket: %w", err)
	}
	if result.Format() != format {
		return nil, fmt.Errorf("gateway changed requested Bucket layout or encryption")
	}
	return &result, nil
}

func (c *Client) GetBucket(ctx context.Context) (*Bucket, error) {
	if err := c.requireSelectedBucket(); err != nil {
		return nil, err
	}
	var result Bucket
	if err := c.doTenant(ctx, http.MethodGet, c.bucketRoute(""), nil, &result); err != nil {
		return nil, err
	}
	if err := validateBucket(result); err != nil {
		return nil, fmt.Errorf("gateway returned an invalid selected Bucket: %w", err)
	}
	if result.ID != c.bucketID {
		return nil, fmt.Errorf("gateway returned selected Bucket %q, want %q", result.ID, c.bucketID)
	}
	if c.formatGuard != nil && result.Format() != c.formatGuard.expected {
		return nil, fmt.Errorf("selected Bucket %q layout or encryption differs from local binding", result.ID)
	}
	return &result, nil
}

func validateBucket(value Bucket) error {
	if value.ID == "" || value.TenantID == "" || value.Name == "" || value.Role == "" {
		return fmt.Errorf("required metadata is missing")
	}
	return value.Format().validate()
}

func (c *Client) BucketHead(ctx context.Context) (*BucketRef, error) {
	if err := c.requireSelectedBucket(); err != nil {
		return nil, err
	}
	var result BucketRef
	route := c.bucketRoute("/head")
	if c.SelectedBucketBranch() != "main" {
		route += "?branch=" + url.QueryEscape(c.SelectedBucketBranch())
	}
	if err := c.doTenant(ctx, http.MethodGet, route, nil, &result); err != nil {
		return nil, err
	}
	if err := ValidateBucketHeadForBranch(c.bucketID, c.SelectedBucketBranch(), result); err != nil {
		return nil, err
	}
	return &result, nil
}

// FetchRefs checks the complete ref set, including conflicts which never move main.
func (c *Client) FetchRefs(ctx context.Context, since uint64) (*nodeapi.RefSnapshot, error) {
	if err := c.requireSelectedBucket(); err != nil {
		return nil, err
	}
	route := c.bucketRoute("/branches")
	if since != 0 {
		route += fmt.Sprintf("?since=%d", since)
	}
	var refs nodeapi.RefSnapshot
	if err := c.doTenant(ctx, http.MethodGet, route, nil, &refs); err != nil {
		return nil, err
	}
	if err := refs.Validate(c.bucketID, since); err != nil {
		return nil, err
	}
	return &refs, nil
}

func (c *Client) BucketBranches(ctx context.Context) ([]BucketRef, error) {
	if err := c.requireSelectedBucket(); err != nil {
		return nil, err
	}
	var response struct {
		Branches []BucketRef `json:"branches"`
	}
	if err := c.doTenant(ctx, http.MethodGet, c.bucketRoute("/branches"), nil, &response); err != nil {
		return nil, err
	}
	for _, value := range response.Branches {
		if err := c.validateRef(value); err != nil {
			return nil, err
		}
	}
	return response.Branches, nil
}

func (c *Client) CreateBucketBranch(ctx context.Context, name, fromCommit string) (*BucketRef, error) {
	if err := c.requireSelectedBucket(); err != nil {
		return nil, err
	}
	name, err := bucketbranch.NormalizeExplicit(name)
	if err != nil {
		return nil, err
	}
	var result BucketRef
	request := struct {
		Name       string `json:"name"`
		FromCommit string `json:"from_commit,omitempty"`
	}{Name: name, FromCommit: fromCommit}
	if err := c.doTenant(ctx, http.MethodPost, c.bucketRoute("/branches"), request, &result); err != nil {
		return nil, err
	}
	if err := c.validateRef(result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) signApply(ctx context.Context, author string, request nodeapi.ApplyRequest) (nodeapi.ApplyRequest, error) {
	if err := ctx.Err(); err != nil {
		return nodeapi.ApplyRequest{}, err
	}
	if c.openCommitSigner != nil {
		signer, err := c.openCommitSigner()
		if err != nil {
			return nodeapi.ApplyRequest{}, err
		}
		return nodeapi.SignApplyWithSigner(ctx, c.bucketID, author, request, time.Now(), signer)
	}
	return nodeapi.SignApply(c.bucketID, author, request, time.Now(), c.commitKey)
}

func (c *Client) signingInfo(ctx context.Context) (nodeapi.SigningInfo, error) {
	var identity nodeapi.SigningInfo
	if err := c.requireSelectedBucket(); err != nil {
		return identity, err
	}
	if err := c.doTenant(ctx, http.MethodGet, c.bucketRoute("/signing-info"), nil, &identity); err != nil {
		return nodeapi.SigningInfo{}, err
	}
	if strings.TrimSpace(identity.Author) == "" || identity.MergeKey == "" {
		return nodeapi.SigningInfo{}, fmt.Errorf("incomplete signing identity")
	}
	return identity, nil
}

// SigningAuthor looks up the current principal to identify later local commits.
// This value does not grant access to the Bucket.
func (c *Client) SigningAuthor(ctx context.Context) (string, error) {
	identity, err := c.signingInfo(ctx)
	return identity.Author, err
}

// PrepareLocalCommit signs offline using a previously observed principal.
// PushBucket verifies the signed author against the live authenticated identity.
func (c *Client) PrepareLocalCommit(ctx context.Context, request nodeapi.ApplyRequest, author string) (*nodeapi.Commit, error) {
	if err := c.requireSelectedBucket(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(author) == "" {
		return nil, fmt.Errorf("a signing author is required for a local commit")
	}
	normalized, err := nodeapi.NormalizeApplyRequest(c.SelectedBucketBranch(), request)
	if err != nil {
		return nil, err
	}
	signed, err := c.signApply(ctx, author, normalized)
	return signed.SignedCommit, err
}

// PrepareCommit lets a durable caller freeze a client signature before
// sending the first push, so recovery needs no access to the old private key.
func (c *Client) PrepareCommit(ctx context.Context, request nodeapi.ApplyRequest) (*nodeapi.Commit, error) {
	author, err := c.SigningAuthor(ctx)
	if err != nil {
		return nil, err
	}
	return c.PrepareLocalCommit(ctx, request, author)
}

func (c *Client) PushBucket(ctx context.Context, request BucketPushRequest) (*BucketPushResult, error) {
	if err := c.requireSelectedBucket(); err != nil {
		return nil, err
	}
	normalized, err := nodeapi.NormalizeApplyRequest(c.SelectedBucketBranch(), nodeapi.ApplyRequest{
		OperationID: request.PushID, Branch: request.Branch, BaseCommit: request.BaseCommit,
		BaseRoot: request.BaseRoot, CandidateRoot: request.CandidateRoot, BaseRevision: request.BaseRevision,
		ChangeSetCID: request.ChangeSetCID, Message: request.Message, MergePolicy: request.MergePolicy,
	})
	if err != nil {
		return nil, err
	}
	identity, err := c.signingInfo(ctx)
	if err != nil {
		return nil, err
	}
	explicit := request.SignedCommit != nil
	if !explicit {
		normalized, err = c.signApply(ctx, identity.Author, normalized)
		if err != nil {
			return nil, err
		}
	} else {
		normalized.SignedCommit = request.SignedCommit
		if err := nodeapi.VerifyApplyCommit(c.bucketID, identity.Author, normalized, *request.SignedCommit); err != nil {
			return nil, err
		}
	}
	request = BucketPushRequest{SignedCommit: normalized.SignedCommit,
		PushID: normalized.OperationID, Branch: normalized.Branch, BaseCommit: normalized.BaseCommit,
		BaseRoot: normalized.BaseRoot, CandidateRoot: normalized.CandidateRoot, BaseRevision: normalized.BaseRevision,
		ChangeSetCID: normalized.ChangeSetCID, Message: normalized.Message, MergePolicy: normalized.MergePolicy,
	}
	data, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	u, err := c.endpoint(c.bucketRoute("/push"))
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.deviceName != "" {
		req.Header.Set("X-Malt-Device-Name", c.deviceName)
	}
	resp, err := c.send(req, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		return nil, c.responseError(resp)
	}
	body, err := readBounded(resp.Body, c.maxJSONResponseBytes, "gateway Bucket push response")
	if err != nil {
		return nil, err
	}
	var result BucketPushResult
	// A malformed optional observation must not invalidate a signed receipt.
	wire := struct {
		*BucketPushResult
		Snapshot json.RawMessage `json:"bucket_head"`
	}{BucketPushResult: &result}
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, fmt.Errorf("decode gateway Bucket push response: %w", err)
	}
	if resp.StatusCode == http.StatusConflict && result.Status != "branched" {
		return nil, responseErrorData(resp.StatusCode, body)
	}
	if err := nodeapi.ValidateApplyResult(c.bucketID, normalized, applyResultFromBucketPush(result)); err != nil {
		return nil, err
	}
	if result.Candidate.Format != normalized.SignedCommit.Format || result.Candidate.PublicKey != normalized.SignedCommit.PublicKey || (explicit && result.Candidate.ID != normalized.SignedCommit.ID) || result.Candidate.Author != identity.Author || (result.Status == "merged" && result.Commit.PublicKey != identity.MergeKey) {
		return nil, fmt.Errorf("unexpected commit signer")
	}
	if err := c.validatePushResult(request, result, resp.StatusCode); err != nil {
		return nil, err
	}
	var snapshot nodeapi.RefSnapshot
	if json.Unmarshal(wire.Snapshot, &snapshot) == nil && snapshot.Validate(c.bucketID, 0) == nil && snapshot.Covers(applyResultFromBucketPush(result)) {
		result.BucketHead = &snapshot
	}
	return &result, nil
}

func (c *Client) bucketRoute(suffix string) string {
	if c == nil || c.bucketID == "" {
		return ""
	}
	return "/v1/buckets/" + url.PathEscape(c.bucketID) + suffix
}

func (c *Client) requireSelectedBucket() error {
	if c == nil || c.bucketID == "" {
		return fmt.Errorf("managed Bucket is not configured")
	}
	if c.tenantBearerToken == "" && c.deviceAuthorizer == nil {
		return fmt.Errorf("tenant authentication is not configured")
	}
	return nil
}

func (c *Client) validateRef(value BucketRef) error {
	if c.bucketID == "" {
		return fmt.Errorf("managed Bucket is not configured")
	}
	if value.BucketID != c.bucketID || value.Name == "" || value.Kind == "" || value.State == "" {
		return fmt.Errorf("gateway returned an invalid Bucket ref")
	}
	if value.CommitID == "" {
		if value.Root != "" || value.Revision != 0 {
			return fmt.Errorf("gateway returned an invalid empty Bucket ref")
		}
		return nil
	}
	if _, err := cid.Parse(value.Root); err != nil || value.Revision == 0 {
		return fmt.Errorf("gateway returned an invalid Bucket ref root")
	}
	return nil
}

// ValidateBucketHead verifies the endpoint-specific main ref contract. Commit
// IDs are intentionally opaque; only their binding to a root and ref
// generation is interpreted here.
func ValidateBucketHead(bucketID string, value BucketRef) error {
	return ValidateBucketHeadForBranch(bucketID, "main", value)
}

// ValidateBucketHeadForBranch verifies the selected writable ref. Explicit
// branches are represented by the Gateway as heads/<name>.
func ValidateBucketHeadForBranch(bucketID, branch string, value BucketRef) error {
	wantName, err := bucketbranch.RefName(branch)
	if err != nil {
		return err
	}
	wantKind := "main"
	if wantName != "main" {
		wantKind = "explicit"
	}
	if strings.TrimSpace(bucketID) == "" || value.BucketID != bucketID || value.Name != wantName || value.Kind != wantKind || value.State != "open" {
		return fmt.Errorf("gateway returned an invalid Bucket %s head", branch)
	}
	if value.CommitID == "" {
		if value.Root != "" || value.Revision != 0 {
			return fmt.Errorf("gateway returned an invalid empty Bucket main head")
		}
		return nil
	}
	if value.Root == "" || value.Revision == 0 {
		return fmt.Errorf("gateway returned an invalid Bucket main head tuple")
	}
	if _, err := cid.Parse(value.Root); err != nil {
		return fmt.Errorf("gateway returned an invalid Bucket main head root")
	}
	return nil
}

func (c *Client) validatePushResult(request BucketPushRequest, value BucketPushResult, statusCode int) error {
	if request.MergePolicy == "preserve" && value.Status == "merged" {
		return fmt.Errorf("gateway merged a candidate despite preserve policy")
	}
	switch value.Status {
	case "fast_forward", "merged":
		if statusCode != http.StatusCreated || value.Branch != nil {
			return fmt.Errorf("gateway returned an inconsistent successful Bucket push")
		}
	case "branched":
		if statusCode != http.StatusConflict || value.Branch == nil {
			return fmt.Errorf("gateway returned an inconsistent conflicted Bucket push")
		}
		if err := c.validateRef(*value.Branch); err != nil {
			return err
		}
	default:
		return fmt.Errorf("gateway returned unsupported Bucket push status %q", value.Status)
	}
	return ValidateBucketPushResult(c.bucketID, request, value)
}

// ValidateBucketPushResult binds an untrusted push result to the selected
// Bucket and the exact request. It is exported so synchronization adapters
// cannot accidentally clear durable work when supplied another Gateway
// implementation that bypasses Client's HTTP validation.
func ValidateBucketPushResult(bucketID string, request BucketPushRequest, value BucketPushResult) error {
	if err := ValidateBucketHeadForBranch(bucketID, request.Branch, value.Head); err != nil {
		return err
	}
	if err := validateBucketCommit(bucketID, value.Candidate); err != nil {
		return fmt.Errorf("gateway returned an invalid Bucket candidate: %w", err)
	}
	if err := validateBucketCommit(bucketID, value.Commit); err != nil {
		return fmt.Errorf("gateway returned an invalid final Bucket commit: %w", err)
	}
	if value.Candidate.Root != request.CandidateRoot {
		return fmt.Errorf("gateway returned a Bucket candidate for a different root")
	}
	if value.Candidate.BaseRoot != request.BaseRoot {
		return fmt.Errorf("gateway returned a Bucket candidate for a different base root")
	}
	if value.Candidate.ChangeSetCID != request.ChangeSetCID || value.Candidate.Message != request.Message {
		return fmt.Errorf("gateway returned a Bucket candidate for different push metadata")
	}
	if !candidateParentsMatchRequest(value.Candidate, request, value.Status == "branched") {
		return fmt.Errorf("gateway returned a Bucket candidate with inconsistent parents")
	}

	switch value.Status {
	case "fast_forward":
		if value.Branch != nil || len(value.Conflicts) != 0 || value.MergeBase != "" || value.Head.CommitID == "" {
			return fmt.Errorf("gateway returned an inconsistent fast-forward Bucket push")
		}
		if !equalBucketCommit(value.Candidate, value.Commit) || value.Commit.Root != request.CandidateRoot {
			return fmt.Errorf("gateway returned a fast-forward result for a different candidate")
		}
		if !refPointsToCommit(value.Head, value.Commit) {
			return fmt.Errorf("gateway returned a fast-forward head that does not point to the final commit")
		}
	case "merged":
		if value.Branch != nil || len(value.Conflicts) != 0 || value.Candidate.ID == value.Commit.ID || value.Head.CommitID == "" {
			return fmt.Errorf("gateway returned an inconsistent merged Bucket push")
		}
		if value.MergeBase != request.BaseRoot {
			return fmt.Errorf("gateway returned a merge result for a different base")
		}
		if len(value.Commit.Parents) != 2 || value.Commit.Parents[0] == "" || value.Commit.Parents[0] == value.Candidate.ID || value.Commit.Parents[1] != value.Candidate.ID {
			return fmt.Errorf("gateway returned a merge commit with inconsistent parents")
		}
		if value.Commit.BaseRoot == "" {
			return fmt.Errorf("gateway returned a merge commit without its remote base root")
		}
		if !refPointsToCommit(value.Head, value.Commit) {
			return fmt.Errorf("gateway returned a merged head that does not point to the final commit")
		}
	case "branched":
		if value.Branch == nil || !equalBucketCommit(value.Candidate, value.Commit) || len(value.Conflicts) == 0 || value.MergeBase != request.BaseRoot {
			return fmt.Errorf("gateway returned an inconsistent conflicted Bucket push")
		}
		if err := validateConflictRef(bucketID, *value.Branch); err != nil {
			return err
		}
		if !refPointsToCommit(*value.Branch, value.Candidate) {
			return fmt.Errorf("gateway returned a conflict branch that does not preserve the candidate")
		}
	default:
		return fmt.Errorf("gateway returned unsupported Bucket push status %q", value.Status)
	}
	return nil
}

func normalizeBucketBranch(raw string) (string, error) {
	return bucketbranch.NormalizeSelector(raw)
}

func validateBucketCommit(bucketID string, value BucketCommit) error {
	if value.ID == "" || value.BucketID != bucketID {
		return fmt.Errorf("commit identity does not match the selected Bucket")
	}
	if _, err := cid.Parse(value.Root); err != nil {
		return fmt.Errorf("invalid commit root")
	}
	if value.BaseRoot != "" {
		if _, err := cid.Parse(value.BaseRoot); err != nil {
			return fmt.Errorf("invalid commit base root")
		}
	}
	if value.ChangeSetCID != "" {
		if _, err := cid.Parse(value.ChangeSetCID); err != nil {
			return fmt.Errorf("invalid commit change-set CID")
		}
	}
	seen := make(map[string]struct{}, len(value.Parents))
	for _, parent := range value.Parents {
		if parent == "" || parent == value.ID {
			return fmt.Errorf("invalid commit parent")
		}
		if _, exists := seen[parent]; exists {
			return fmt.Errorf("duplicate commit parent")
		}
		seen[parent] = struct{}{}
	}
	return nil
}

func candidateParentsMatchRequest(candidate BucketCommit, request BucketPushRequest, allowMissing bool) bool {
	if request.BaseCommit == "" {
		return len(candidate.Parents) == 0
	}
	if allowMissing && len(candidate.Parents) == 0 {
		// A history-conflict branch may preserve a candidate whose claimed base
		// could not be resolved, so there is no authenticated parent edge.
		return true
	}
	return len(candidate.Parents) == 1 && candidate.Parents[0] == request.BaseCommit
}

func validateConflictRef(bucketID string, value BucketRef) error {
	nameParts := strings.Split(value.Name, "/")
	if value.BucketID != bucketID || value.Kind != "conflict" || value.State != "open" || len(nameParts) != 3 || nameParts[0] != "conflicts" || nameParts[1] == "" || nameParts[2] == "" {
		return fmt.Errorf("gateway returned an invalid Bucket conflict branch")
	}
	if value.CommitID == "" || value.Root == "" || value.Revision == 0 {
		return fmt.Errorf("gateway returned an empty Bucket conflict branch")
	}
	if _, err := cid.Parse(value.Root); err != nil {
		return fmt.Errorf("gateway returned an invalid Bucket conflict branch root")
	}
	return nil
}

func refPointsToCommit(ref BucketRef, commit BucketCommit) bool {
	return ref.BucketID == commit.BucketID && ref.CommitID == commit.ID && ref.Root == commit.Root
}

func equalBucketCommit(left, right BucketCommit) bool {
	if left.ID != right.ID || left.BucketID != right.BucketID || left.Root != right.Root || left.BaseRoot != right.BaseRoot || left.CommitSignature != right.CommitSignature || left.Author != right.Author || left.Credential != right.Credential || left.ChangeSetCID != right.ChangeSetCID || left.Message != right.Message || !left.CreatedAt.Equal(right.CreatedAt) || len(left.Parents) != len(right.Parents) {
		return false
	}
	for i := range left.Parents {
		if left.Parents[i] != right.Parents[i] {
			return false
		}
	}
	return true
}
