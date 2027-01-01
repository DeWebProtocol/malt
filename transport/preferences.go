package transport

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"

	"github.com/dewebprotocol/malt-client/internal/strictjson"
)

// BucketPreferences are service-local display settings. Revision is a
// concurrency token for these settings only and is unrelated to a Head.
type BucketPreferences struct {
	BucketID string `json:"bucket_id"`
	Revision uint64 `json:"revision"`
	History  string `json:"history"`
	Name     string `json:"name"`
}

var bucketName = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?/[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
var preferenceID = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")

func (c *Client) preferences(ctx context.Context, route, expected string) (*BucketPreferences, error) {
	var raw json.RawMessage
	if err := c.doTenant(ctx, http.MethodGet, route, nil, &raw); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	var prefs BucketPreferences
	if strictjson.Decode(raw, &fields) != nil || len(fields) != 4 {
		return nil, errors.New("invalid Bucket settings")
	}
	for _, key := range []string{"bucket_id", "revision", "history", "name"} {
		if len(fields[key]) == 0 || string(fields[key]) == "null" {
			return nil, errors.New("missing Bucket settings field")
		}
	}
	if json.Unmarshal(raw, &prefs) != nil || !preferenceID.MatchString(prefs.BucketID) ||
		(expected != "" && prefs.BucketID != expected) || (prefs.Name != "" && !bucketName.MatchString(prefs.Name)) ||
		(prefs.History != "full" && prefs.History != "latest") {
		return nil, errors.New("unexpected Bucket settings")
	}
	return &prefs, nil
}

func (c *Client) BucketPreferences(ctx context.Context) (*BucketPreferences, error) {
	if err := c.requireSelectedBucket(); err != nil {
		return nil, err
	}
	return c.preferences(ctx, c.bucketRoute("/preferences"), c.bucketID)
}

// ResolveBucketName does not select the result or promote a Root. A caller
// with a pinned Bucket must reject any different mapping, even on a retry.
func (c *Client) ResolveBucketName(ctx context.Context, name, expected string) (*BucketPreferences, error) {
	if !bucketName.MatchString(name) || (expected != "" && !preferenceID.MatchString(expected)) {
		return nil, errors.New("expected a handle/slug and optional stable Bucket ID")
	}
	prefs, err := c.preferences(ctx, "/v1/names/"+name, expected)
	if err != nil {
		return nil, err
	}
	if prefs.Name != name {
		return nil, errors.New("unexpected name binding")
	}
	return prefs, nil
}
