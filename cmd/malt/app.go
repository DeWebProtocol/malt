package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"time"

	"github.com/dewebprotocol/malt-client/application"
	"github.com/dewebprotocol/malt-client/internal/strictjson"
	"github.com/dewebprotocol/malt-client/transport"
	"github.com/dewebprotocol/malt-client/unixfs"
	"github.com/dewebprotocol/malt-core/maltcid"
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
		ctx, cancel := context.WithTimeout(c.Context(), 2*time.Minute)
		defer cancel()
		return exportApp(ctx, c.InOrStdin(), c.OutOrStdout(), bucket, root)
	}}
	export.Flags().String("root", "", "Caller-selected Root CID (required)")
	export.Flags().String("bucket", "", "Expected Bucket ID (required)")
	app.AddCommand(export)
	rootCmd.AddCommand(app)
}

func exportApp(ctx context.Context, in io.Reader, out io.Writer, bucket, root string) error {
	// Do not expose gateway error text, record paths or credentials in diagnostics.
	invalid := errors.New(`{"code":"INVALID_INPUT"}`)
	denied := errors.New(`{"code":"DENIED"}`)
	key, err := cid.Decode(root)
	if err != nil {
		return invalid
	}
	if _, _, err = maltcid.ParseRoot(key); err != nil {
		return invalid
	}
	var grant map[string]string
	raw, err := io.ReadAll(io.LimitReader(in, 8193))
	if err != nil || len(raw) > 8192 || strictjson.Decode(raw, &grant) != nil || len(grant) != 3 || grant["bucket_id"] != bucket ||
		!regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$").MatchString(bucket) || !regexp.MustCompile("^maltro[.][a-zA-Z0-9_-]+[.][a-zA-Z0-9_-]+$").MatchString(grant["token"]) {
		return invalid
	}
	u, err := url.Parse(grant["gateway"])
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return invalid
	}
	client, err := transport.New(transport.Options{BaseURL: grant["gateway"], BucketID: bucket, TenantBearerToken: grant["token"], MaxBlobResponseBytes: 4 << 20})
	if err != nil {
		return invalid
	}
	info, err := client.GetBucket(ctx)
	if err != nil || info.Role != "reader" || info.Encryption != "" || (info.State != "active" && info.State != "read_only") {
		return denied
	}
	reader, err := unixfs.NewReader(unixfs.ReaderOptions{Layout: unixfs.LayoutKind(info.Layout), Remote: client, Blocks: client})
	if err != nil {
		return invalid
	}
	result, err := application.ExportApp(ctx, reader, key)
	if err != nil {
		var apiErr *transport.Error
		if errors.As(err, &apiErr) && (apiErr.StatusCode == 401 || apiErr.StatusCode == 403) {
			return denied
		}
		if errors.Is(err, application.ErrIncompleteApp) {
			return errors.New(`{"code":"INCOMPLETE_VIEW"}`)
		}
		return errors.New(`{"code":"VERIFY_FAILED"}`)
	}
	fresh, err := client.GetBucket(ctx)
	if err != nil || fresh.Role != "reader" || fresh.Format() != info.Format() || fresh.State != info.State || fresh.TenantID != info.TenantID {
		return denied
	}
	if err := json.NewEncoder(out).Encode(struct {
		*application.AppSnapshot
		Bucket   string `json:"bucket_id"`
		Complete bool   `json:"complete"`
	}{result, bucket, true}); err != nil {
		return fmt.Errorf("write export: %w", err)
	}
	return nil
}
