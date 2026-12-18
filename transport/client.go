package transport

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/dewebprotocol/malt-client/internal/cas"
	"github.com/dewebprotocol/malt-client/nodeapi"
	cid "github.com/ipfs/go-cid"
)

// Error is a structured managed-gateway API error.
type Error struct {
	StatusCode int
	Message    string
}

func (e *Error) Error() string {
	return fmt.Sprintf("gateway API error (%d): %s", e.StatusCode, e.Message)
}

// Options configures the public managed-gateway transport.
type Options struct {
	// CommitKey supplies a raw Ed25519 key. OpenCommitSigner
	// selects a different signer (e.g. SSH) on demand. Configure at most
	// one. By default a Bucket client signs with its own ephemeral key.
	// Frozen signed pushes can be replayed without the original key.
	CommitKey        ed25519.PrivateKey
	OpenCommitSigner func() (nodeapi.CommitSigner, error)
	BaseURL          string
	HTTPClient       *http.Client
	// TenantBearerToken authenticates managed Bucket routes. BucketID selects
	// the Bucket-scoped native MALT and CAS endpoints. DeviceAuthorizer is the
	// preferred proof-of-possession alternative for an interactive login.
	TenantBearerToken string
	DeviceAuthorizer  DeviceAuthorizer
	// DeviceName is optional, untrusted display metadata for Bucket pushes.
	DeviceName string
	BucketID   string
	// ExpectedBucketFormat pins an operation to the layout and encryption
	// stored when its workspace was bound. Nil leaves the format unpinned.
	ExpectedBucketFormat *BucketFormat
	// BucketBranch selects the writable Bucket ref used by head and push
	// operations. Empty means main. The optional heads/ namespace is retained
	// when the logical branch name itself starts with heads/.
	BucketBranch string
	// OperatorBearerToken is sent only by MetricsWithStorage. Non-loopback HTTP
	// base URLs are rejected when it is configured, and credentialed redirects
	// are never followed.
	OperatorBearerToken   string
	MaxJSONResponseBytes  int64
	MaxBlobResponseBytes  int64
	MaxErrorResponseBytes int64
}

// DeviceAuthorizer adds a fresh proof-of-possession signature to one outgoing
// request. Implementations own their private-key and replay-counter storage.
type DeviceAuthorizer interface {
	Authorize(*http.Request) error
}

const (
	DefaultMaxJSONResponseBytes  int64 = 96 << 20
	DefaultMaxBlobResponseBytes  int64 = 64 << 20
	DefaultMaxErrorResponseBytes int64 = 1 << 20
)

// Client is a thin HTTP transport. It never establishes trust in a returned
// root, target, ProofList, or payload.
type Client struct {
	commitKey             ed25519.PrivateKey
	openCommitSigner      func() (nodeapi.CommitSigner, error)
	before                beforeImages
	baseURL               string
	http                  *http.Client
	operatorBearerToken   string
	tenantBearerToken     string
	deviceAuthorizer      DeviceAuthorizer
	deviceName            string
	bucketID              string
	formatGuard           *bucketFormatGuard
	bucketBranch          string
	maxJSONResponseBytes  int64
	maxBlobResponseBytes  int64
	maxErrorResponseBytes int64
}

// New creates a transport from explicit options.
func New(opts Options) (*Client, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid gateway base URL: %w", err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("gateway base URL must be absolute")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("gateway base URL must use http or https")
	}
	operatorToken := strings.TrimSpace(opts.OperatorBearerToken)
	if operatorToken != "" && parsed.Scheme != "https" && !isLoopbackGatewayHost(parsed.Hostname()) {
		return nil, fmt.Errorf("operator bearer token requires HTTPS or a loopback HTTP gateway base URL")
	}
	deviceName := strings.TrimSpace(opts.DeviceName)
	if len(deviceName) > 64 || strings.ContainsAny(deviceName, "\r\n\x00") {
		return nil, fmt.Errorf("invalid device display name")
	}
	tenantToken := strings.TrimSpace(opts.TenantBearerToken)
	deviceAuthorizer := opts.DeviceAuthorizer
	bucketID := strings.TrimSpace(opts.BucketID)
	bucketBranch, err := normalizeBucketBranch(opts.BucketBranch)
	if err != nil {
		return nil, err
	}
	if tenantToken != "" && deviceAuthorizer != nil {
		return nil, fmt.Errorf("configure either a tenant bearer token or a device authorizer, not both")
	}
	if bucketID != "" && tenantToken == "" && deviceAuthorizer == nil {
		return nil, fmt.Errorf("managed Bucket ID requires tenant authentication")
	}
	if (tenantToken != "" || deviceAuthorizer != nil) && parsed.Scheme != "https" && !isLoopbackGatewayHost(parsed.Hostname()) {
		return nil, fmt.Errorf("tenant authentication requires HTTPS or a loopback HTTP gateway base URL")
	}
	maxJSON, err := responseLimit(opts.MaxJSONResponseBytes, DefaultMaxJSONResponseBytes, "JSON")
	if err != nil {
		return nil, err
	}
	maxBlob, err := responseLimit(opts.MaxBlobResponseBytes, DefaultMaxBlobResponseBytes, "blob")
	if err != nil {
		return nil, err
	}
	maxError, err := responseLimit(opts.MaxErrorResponseBytes, DefaultMaxErrorResponseBytes, "error")
	if err != nil {
		return nil, err
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Minute}
	}
	var commitKey ed25519.PrivateKey
	if opts.CommitKey != nil {
		if opts.OpenCommitSigner != nil {
			return nil, fmt.Errorf("configure either a commit key or a commit signer")
		}
		if len(opts.CommitKey) != ed25519.PrivateKeySize {
			return nil, fmt.Errorf("invalid commit key")
		}
		commitKey = ed25519.NewKeyFromSeed(opts.CommitKey.Seed())
		if !commitKey.Equal(opts.CommitKey) {
			return nil, fmt.Errorf("inconsistent commit key")
		}
	} else if bucketID != "" && opts.OpenCommitSigner == nil {
		_, commitKey, err = ed25519.GenerateKey(nil)
		if err != nil {
			return nil, err
		}
	}
	c := &Client{commitKey: commitKey, openCommitSigner: opts.OpenCommitSigner, deviceName: deviceName,
		baseURL: baseURL, http: httpClient, operatorBearerToken: operatorToken,
		tenantBearerToken: tenantToken, deviceAuthorizer: deviceAuthorizer,
		bucketID: bucketID, bucketBranch: bucketBranch,
		maxJSONResponseBytes: maxJSON, maxBlobResponseBytes: maxBlob, maxErrorResponseBytes: maxError,
	}
	if opts.ExpectedBucketFormat != nil {
		if bucketID == "" {
			return nil, fmt.Errorf("expected Bucket format requires a selected Bucket")
		}
		if err := opts.ExpectedBucketFormat.validate(); err != nil {
			return nil, err
		}
		metadata, err := c.endpoint(c.bucketRoute(""))
		if err != nil {
			return nil, err
		}
		c.formatGuard = &bucketFormatGuard{expected: *opts.ExpectedBucketFormat, metadataPath: metadata.Path}
	}
	return c, nil
}

// NewWithBaseURL creates a validated client with the default HTTP timeout.
func NewWithBaseURL(baseURL string) (*Client, error) {
	return New(Options{BaseURL: baseURL})
}

// Health checks managed-gateway health.
func (c *Client) Health(ctx context.Context) (*HealthResponse, error) {
	var response HealthResponse
	if err := c.do(ctx, http.MethodGet, "/healthz", nil, nil, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// Put stores an immutable raw payload and checks the returned CID.
func (c *Client) Put(ctx context.Context, data []byte) (cid.Cid, error) {
	return c.PutWithCodec(ctx, data, cid.Raw)
}

// PutWithCodec stores an immutable payload under the requested CID codec and
// rejects a response that is not the canonical CID for those bytes.
func (c *Client) PutWithCodec(ctx context.Context, data []byte, codec uint64) (cid.Cid, error) {
	var response struct {
		CID string `json:"cid"`
	}
	if err := c.doRawNative(ctx, http.MethodPost, "/v1/cas", map[string]string{
		"codec": strconv.FormatUint(cas.NormalizeCodec(codec), 10),
	}, "application/octet-stream", bytes.NewReader(data), &response); err != nil {
		return cid.Undef, err
	}
	got, err := cid.Parse(response.CID)
	if err != nil {
		return cid.Undef, fmt.Errorf("%w: gateway returned invalid CAS CID: %v", cas.ErrCorruptedBlock, err)
	}
	want, err := cas.CIDForBlock(cas.Block{Data: data, Codec: codec})
	if err != nil {
		return cid.Undef, err
	}
	if !got.Equals(want) {
		return cid.Undef, fmt.Errorf("%w: gateway returned CAS CID %s, want %s", cas.ErrCorruptedBlock, got, want)
	}
	return got, nil
}

// Get reads one immutable payload and validates its CID before returning it.
func (c *Client) Get(ctx context.Context, key cid.Cid) ([]byte, error) {
	if c == nil || c.bucketID == "" {
		return nil, fmt.Errorf("single-value CAS Get requires a configured managed Bucket")
	}
	data, err := c.getRaw(ctx, key)
	if err != nil {
		return nil, err
	}
	want, err := key.Prefix().Sum(data)
	if err != nil || !want.Equals(key) {
		return nil, fmt.Errorf("%w: gateway CAS body does not match CID %s", cas.ErrCorruptedBlock, key)
	}
	return data, nil
}

func (c *Client) getRaw(ctx context.Context, key cid.Cid) ([]byte, error) {
	if !key.Defined() {
		return nil, fmt.Errorf("%w: gateway CAS key is undefined", cas.ErrCorruptedBlock)
	}
	u, err := c.endpoint(c.nativeRoute("/v1/cas/" + url.PathEscape(key.String())))
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.send(req, c.bucketID != "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		responseErr := c.responseError(resp)
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: %w", cas.ErrNotFound, responseErr)
		}
		return nil, responseErr
	}
	data, err := readBounded(resp.Body, c.maxBlobResponseBytes, "gateway CAS body")
	if err != nil {
		return nil, err
	}
	return data, nil
}

// Has checks whether the gateway CAS contains a payload.
func (c *Client) Has(ctx context.Context, key cid.Cid) (bool, error) {
	if c == nil || c.bucketID == "" {
		return false, fmt.Errorf("single-value CAS Has requires a configured managed Bucket")
	}
	if !key.Defined() {
		return false, fmt.Errorf("%w: gateway CAS key is undefined", cas.ErrCorruptedBlock)
	}
	u, err := c.endpoint(c.nativeRoute("/v1/cas/" + url.PathEscape(key.String())))
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.String(), nil)
	if err != nil {
		return false, err
	}
	resp, err := c.send(req, true)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, c.responseError(resp)
	}
	return true, nil
}

func (c *Client) endpoint(route string) (*url.URL, error) {
	if c == nil || c.http == nil {
		return nil, fmt.Errorf("gateway client is nil")
	}
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return nil, err
	}
	routeURL, err := url.Parse(route)
	if err != nil {
		return nil, err
	}
	u.Path = path.Join(u.Path, routeURL.Path)
	u.RawQuery = routeURL.RawQuery
	return u, nil
}

func (c *Client) nativeRoute(route string) string {
	if c == nil || c.bucketID == "" {
		return route
	}
	return "/v1/buckets/" + url.PathEscape(c.bucketID) + strings.TrimPrefix(route, "/v1")
}

func (c *Client) responseError(resp *http.Response) error {
	data, err := readBounded(resp.Body, c.maxErrorResponseBytes, "gateway error response")
	if err != nil {
		return &Error{StatusCode: resp.StatusCode, Message: err.Error()}
	}
	return responseErrorData(resp.StatusCode, data)
}

func responseErrorData(statusCode int, data []byte) error {
	var apiErr errorResponse
	if err := json.Unmarshal(data, &apiErr); err == nil {
		if message := apiErr.messageText(); message != "" {
			return &Error{StatusCode: statusCode, Message: message}
		}
	}
	return &Error{StatusCode: statusCode, Message: http.StatusText(statusCode)}
}

func (c *Client) do(ctx context.Context, method, route string, query map[string]string, body, out any) error {
	return c.doWithAuth(ctx, method, route, query, body, out, false)
}

func (c *Client) doNative(ctx context.Context, method, route string, query map[string]string, body, out any) error {
	return c.doWithAuth(ctx, method, c.nativeRoute(route), query, body, out, c.bucketID != "")
}

func (c *Client) doTenant(ctx context.Context, method, route string, body, out any) error {
	return c.doWithAuth(ctx, method, route, nil, body, out, true)
}

func (c *Client) doWithAuth(ctx context.Context, method, route string, query map[string]string, body, out any, tenantAuth bool) error {
	u, err := c.endpoint(route)
	if err != nil {
		return err
	}
	values := u.Query()
	for key, value := range query {
		values.Set(key, value)
	}
	u.RawQuery = values.Encode()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tenantAuth {
		return c.executeTenant(req, out)
	}
	return c.execute(req, out)
}

func (c *Client) doRaw(ctx context.Context, method, route string, query map[string]string, contentType string, body io.Reader, out any) error {
	return c.doRawWithAuth(ctx, method, route, query, contentType, body, out, false)
}

func (c *Client) doRawNative(ctx context.Context, method, route string, query map[string]string, contentType string, body io.Reader, out any) error {
	return c.doRawWithAuth(ctx, method, c.nativeRoute(route), query, contentType, body, out, c.bucketID != "")
}

func (c *Client) doRawWithAuth(ctx context.Context, method, route string, query map[string]string, contentType string, body io.Reader, out any, tenantAuth bool) error {
	u, err := c.endpoint(route)
	if err != nil {
		return err
	}
	values := u.Query()
	for key, value := range query {
		values.Set(key, value)
	}
	u.RawQuery = values.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if tenantAuth {
		return c.executeTenant(req, out)
	}
	return c.execute(req, out)
}

// PostMerkleDAGResolve sends one request to the fixed Merkle-DAG resolve
// compatibility route. The request and response remain untrusted profile JSON;
// the merkledag application owns their strict codec and local replay.
func (c *Client) PostMerkleDAGResolve(ctx context.Context, request []byte) ([]byte, error) {
	return c.postProfile(ctx, "/v1/compat/merkledag/resolve", request, "")
}

// PostMerkleDAGRead sends one request to the fixed Merkle-DAG read
// compatibility route. It cannot be used to address arbitrary gateway routes.
func (c *Client) PostMerkleDAGRead(ctx context.Context, request []byte) ([]byte, error) {
	return c.postProfile(ctx, "/v1/compat/merkledag/read", request, "")
}

func (c *Client) postProfile(ctx context.Context, route string, body []byte, accept string) ([]byte, error) {
	u, err := c.endpoint(c.nativeRoute(route))
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := c.send(req, c.bucketID != "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.responseError(resp)
	}
	if accept != "" {
		mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil || mediaType != accept {
			return nil, fmt.Errorf("unexpected gateway profile Content-Type %q, expected %s", resp.Header.Get("Content-Type"), accept)
		}
	}
	return readBounded(resp.Body, c.maxJSONResponseBytes, "gateway profile response")
}

func (c *Client) execute(req *http.Request, out any) error {
	return c.executeWithClient(c.http, req, out)
}

func (c *Client) executeTenant(req *http.Request, out any) error {
	if err := c.authorizeTenant(req); err != nil {
		return err
	}
	return c.executeCredentialed(req, out)
}

func (c *Client) send(req *http.Request, tenantAuth bool) (*http.Response, error) {
	if !tenantAuth {
		return c.http.Do(req)
	}
	if err := c.authorizeTenant(req); err != nil {
		return nil, err
	}
	httpClient := *c.http
	httpClient.CheckRedirect = func(next *http.Request, _ []*http.Request) error {
		return fmt.Errorf("refusing credentialed gateway redirect to %s", next.URL.Redacted())
	}
	return httpClient.Do(req)
}

func (c *Client) authorizeTenant(req *http.Request) error {
	if c == nil {
		return fmt.Errorf("tenant authentication is not configured")
	}
	if err := c.formatGuard.check(c, req); err != nil {
		return err
	}
	if c.deviceAuthorizer != nil {
		return c.deviceAuthorizer.Authorize(req)
	}
	if c.tenantBearerToken == "" {
		return fmt.Errorf("tenant authentication is not configured")
	}
	req.Header.Set("Authorization", "Bearer "+c.tenantBearerToken)
	return nil
}

func (c *Client) executeCredentialed(req *http.Request, out any) error {
	httpClient := *c.http
	httpClient.CheckRedirect = func(next *http.Request, _ []*http.Request) error {
		return fmt.Errorf("refusing credentialed gateway redirect to %s", next.URL.Redacted())
	}
	return c.executeWithClient(&httpClient, req, out)
}

func (c *Client) executeWithClient(httpClient *http.Client, req *http.Request, out any) error {
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.responseError(resp)
	}
	if out == nil {
		_, err := readBounded(resp.Body, c.maxJSONResponseBytes, "gateway response")
		return err
	}
	data, err := readBounded(resp.Body, c.maxJSONResponseBytes, "gateway JSON response")
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode gateway JSON response: %w", err)
	}
	return nil
}

func isLoopbackGatewayHost(host string) bool {
	if strings.EqualFold(strings.TrimSpace(host), "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func responseLimit(value, fallback int64, kind string) (int64, error) {
	if value < 0 {
		return 0, fmt.Errorf("maximum %s response size must not be negative", kind)
	}
	if value == 0 {
		return fallback, nil
	}
	return value, nil
}

func readBounded(reader io.Reader, limit int64, description string) ([]byte, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("%s limit is invalid", description)
	}
	readLimit := limit
	if limit < int64(^uint64(0)>>1) {
		readLimit++
	}
	data, err := io.ReadAll(io.LimitReader(reader, readLimit))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s exceeds %d-byte limit", description, limit)
	}
	return data, nil
}
