package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestStreamRefRevisions(t *testing.T) {
	const initial = "event: head\r\ndata: " + `{"name":"heads/team/photos","kind":"explicit","state":"open","bucket_id":"docs","revision":0,"refs_revision":4}` + "\r\n\r\n"
	changed := strings.Replace(initial, "revision\":4", "revision\":7", 1)
	for _, tc := range []struct {
		name, body string
		want       []uint64
		fail       bool
	}{
		{"burst", initial + initial + "event: ping\ndata: {}\n\n" + changed, []uint64{4, 7}, false},
		{"foreign", strings.Replace(initial, "docs", "other", 1), nil, true},
		{"branch", strings.Replace(initial, "team/photos", "team/videos", 1), nil, true},
		{"missing", strings.Replace(initial, "refs_revision", "cursor", 1), nil, true},
		{"rollback", changed + initial, []uint64{7}, true},
		{"oversized", strings.Repeat("data: 1234\n", 7000) + "\n" + initial, nil, true},
		{"truncated", strings.TrimSpace(initial), nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := updateRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/v1/buckets/docs/head/events" || r.URL.Query().Get("branch") != "team/photos" || r.Header.Get("Authorization") != "Bearer token" || r.Header.Get("Accept") != "text/event-stream" {
					t.Fatal("incorrect stream binding")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			c, err := New(Options{BaseURL: "https://node.test", TenantBearerToken: "token", BucketID: "docs", BucketBranch: "team/photos", HTTPClient: &http.Client{Transport: rt}})
			if err != nil {
				t.Fatal(err)
			}
			var got []uint64
			err = c.StreamRefRevisions(t.Context(), func(revision uint64) { got = append(got, revision) })
			if !slices.Equal(got, tc.want) || (err != nil) != tc.fail {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}

func TestStreamRefCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rt := updateRoundTrip(func(r *http.Request) (*http.Response, error) {
		cancel()
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	c, err := New(Options{BaseURL: "https://node.test", TenantBearerToken: "token", BucketID: "docs", HTTPClient: &http.Client{Transport: rt}})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.StreamRefRevisions(ctx, func(uint64) { t.Fatal("unexpected event") }); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled stream: %v", err)
	}
}
