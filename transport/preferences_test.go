package transport

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBucketPreferences(t *testing.T) {
	for _, fields := range []string{`"revision":0`, `"revision":-1`, `"revision":null`, `"revision":0,"revision":1`, `"Revision":0`} {
		t.Run(fields, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/buckets/sample/preferences" {
					t.Error(r.URL)
				}
				fmt.Fprintf(w, `{"bucket_id":"sample","history":"latest","name":"team/demo",%s}`, fields)
			}))
			defer server.Close()
			c, err := New(Options{BaseURL: server.URL, BucketID: "sample", TenantBearerToken: "test"})
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.BucketPreferences(t.Context())
			if (err == nil) != (fields == `"revision":0`) {
				t.Fatal(got, err)
			}
		})
	}
}

func TestResolveBucketName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/names/team/demo" {
			t.Error(r.URL)
		}
		fmt.Fprint(w, `{"bucket_id":"sample","history":"full","name":"team/demo","revision":1}`)
	}))
	defer server.Close()
	c, err := New(Options{BaseURL: server.URL + "/api", BucketID: "original", TenantBearerToken: "test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []struct {
		name, expected string
		ok             bool
	}{{"team/demo", "sample", true}, {"team/demo", "", true}, {"team/demo", "other", false}, {"team/..", "", false}, {"team/a%2fb", "", false}, {"team/Demo", "", false}} {
		_, err := c.ResolveBucketName(t.Context(), input.name, input.expected)
		if (err == nil) != input.ok || c.SelectedBucket() != "original" {
			t.Fatal(input, err)
		}
	}
}
