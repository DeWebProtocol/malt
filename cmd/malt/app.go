package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/dewebprotocol/malt-client/application"
	"github.com/dewebprotocol/malt-client/internal/strictjson"
	"github.com/dewebprotocol/malt-client/transport"
	"github.com/dewebprotocol/malt-client/unixfs"
	"github.com/dewebprotocol/malt-core/maltcid"
	"github.com/dewebprotocol/malt-core/protocol"
	"github.com/ipfs/go-cid"
	"github.com/spf13/cobra"
)

func init() {
	app := &cobra.Command{Use: "app", Short: "Read verified Studio app snapshots"}
	export := &cobra.Command{Use: "export", Short: "Export a store instance as JSON using an explicit read delegation on stdin", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		c.SilenceUsage = true
		c.SilenceErrors = true
		root, _ := c.Flags().GetString("root")
		bucket, _ := c.Flags().GetString("bucket")
		// A full export may need several authenticated requests per path
		// component, with the deployed edge admitting ten requests a second.
		ctx, cancel := context.WithTimeout(c.Context(), 30*time.Minute)
		defer cancel()
		return exportApp(ctx, c.InOrStdin(), c.OutOrStdout(), bucket, root)
	}}
	export.Flags().String("root", "", "Caller-selected Root CID (required)")
	export.Flags().String("bucket", "", "Expected Bucket ID (required)")
	app.AddCommand(export)
	addConnectedApps(app)
	rootCmd.AddCommand(app)
}

var (
	errAppInvalid = errors.New(`{"code":"INVALID_INPUT"}`)
	errAppDenied  = errors.New(`{"code":"DENIED"}`)
	bucketPattern = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")
	readerToken   = regexp.MustCompile("^maltro[.][a-zA-Z0-9_-]+[.][a-zA-Z0-9_-]+$")
)

// The delegation never enters the public snapshot, profile or Node process.
type appGrant struct {
	gateway, bucket, token string
}

func parseGrant(raw []byte) (appGrant, error) {
	var fields map[string]string
	if len(raw) > 8192 || strictjson.Decode(raw, &fields) != nil || len(fields) != 3 ||
		!bucketPattern.MatchString(fields["bucket_id"]) || !readerToken.MatchString(fields["token"]) {
		return appGrant{}, errAppInvalid
	}
	u, err := url.Parse(fields["gateway"])
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return appGrant{}, errAppInvalid
	}
	return appGrant{fields["gateway"], fields["bucket_id"], fields["token"]}, nil
}

type verifiedApp struct {
	*application.AppSnapshot
	Bucket   string `json:"bucket_id"`
	Complete bool   `json:"complete"`
}

func exportApp(ctx context.Context, in io.Reader, out io.Writer, bucket, root string) error {
	raw, err := io.ReadAll(io.LimitReader(in, 8193))
	if err != nil {
		return errAppInvalid
	}
	grant, err := parseGrant(raw)
	if err != nil || grant.bucket != bucket {
		return errAppInvalid
	}
	snapshot, err := loadVerifiedApp(ctx, grant, root, nil)
	if err != nil {
		return err
	}
	if err := json.NewEncoder(out).Encode(snapshot); err != nil {
		return fmt.Errorf("write export: %w", err)
	}
	return nil
}

// The optional local projection is trusted code. Its result must stay private
// until the same Reader's authority has been checked again after processing.
func loadVerifiedApp(ctx context.Context, grant appGrant, root string, project func(verifiedApp) error) (verifiedApp, error) {
	key, err := cid.Decode(root)
	if err != nil {
		return verifiedApp{}, errAppInvalid
	}
	if _, _, err = maltcid.ParseRoot(key); err != nil {
		return verifiedApp{}, errAppInvalid
	}
	gateway, err := transport.New(transport.Options{BaseURL: grant.gateway, BucketID: grant.bucket, TenantBearerToken: grant.token, MaxBlobResponseBytes: 4 << 20})
	if err != nil {
		return verifiedApp{}, errAppInvalid
	}
	client := &appExportReads{gateway: gateway}
	info, err := client.GetBucket(ctx)
	if err != nil || info.Role != "reader" || info.Encryption != "" || (info.State != "active" && info.State != "read_only") {
		return verifiedApp{}, errAppDenied
	}
	reader, err := unixfs.NewReader(unixfs.ReaderOptions{Layout: unixfs.LayoutKind(info.Layout), Remote: client, Blocks: client})
	if err != nil {
		return verifiedApp{}, errAppInvalid
	}
	result, err := application.ExportApp(ctx, reader, key)
	if err != nil {
		var apiErr *transport.Error
		if errors.As(err, &apiErr) && (apiErr.StatusCode == 401 || apiErr.StatusCode == 403) {
			return verifiedApp{}, errAppDenied
		}
		if errors.Is(err, application.ErrIncompleteApp) {
			return verifiedApp{}, errors.New(`{"code":"INCOMPLETE_VIEW"}`)
		}
		return verifiedApp{}, errors.New(`{"code":"VERIFY_FAILED"}`)
	}
	snapshot := verifiedApp{result, grant.bucket, true}
	if project != nil {
		if err := project(snapshot); err != nil {
			return verifiedApp{}, err
		}
	}
	fresh, err := client.GetBucket(ctx)
	if err != nil || ctx.Err() != nil || fresh.Role != "reader" || fresh.Format() != info.Format() || fresh.State != info.State || fresh.TenantID != info.TenantID {
		return verifiedApp{}, errAppDenied
	}
	return snapshot, nil
}

// appExportReads belongs to one sequential export. Keep the retry surface
// limited to these three read operations, including the final grant check.
type appExportReads struct {
	gateway *transport.Client
	next    time.Time
}

func (r *appExportReads) GetBucket(ctx context.Context) (*transport.Bucket, error) {
	return readApp(ctx, r, func() (*transport.Bucket, error) { return r.gateway.GetBucket(ctx) })
}

func (r *appExportReads) Authenticate(ctx context.Context, q protocol.AuthenticationRequest) (*protocol.AuthenticationResult, error) {
	return readApp(ctx, r, func() (*protocol.AuthenticationResult, error) { return r.gateway.Authenticate(ctx, q) })
}

func (r *appExportReads) Get(ctx context.Context, key cid.Cid) ([]byte, error) {
	return readApp(ctx, r, func() ([]byte, error) { return r.gateway.Get(ctx, key) })
}

func readApp[T any](ctx context.Context, r *appExportReads, read func() (T, error)) (T, error) {
	const interval = time.Second / 10
	var zero T
	for attempt := 0; ; attempt++ {
		if delay := time.Until(r.next); delay > 0 {
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-time.After(delay):
			}
		}
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		// Pace subsequent requests only after a rate limit was observed.
		if !r.next.IsZero() {
			r.next = time.Now().Add(interval)
		}
		value, err := read()
		var apiErr *transport.Error
		if attempt == 4 || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests {
			return value, err
		}
		r.next = time.Now().Add((2 * interval) << attempt)
	}
}
