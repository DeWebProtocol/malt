package gateway_test

import (
	"net/http"
	"testing"

	"github.com/dewebprotocol/malt-client/gateway"
	"github.com/dewebprotocol/malt-client/node"
	"github.com/dewebprotocol/malt-client/storage/kv/memory"
	"github.com/dewebprotocol/malt-client/transport"
)

func TestSelfHostedBucketAdvertisesPinnedEncryption(t *testing.T) {
	store := memory.New()
	defer store.Close()
	n, err := node.Open(t.Context(), node.Config{KV: store, BucketID: "bkt_private", Encryption: "e2ee"})
	if err != nil {
		t.Fatal(err)
	}
	h, err := gateway.NewHandler(n, token)
	if err != nil {
		t.Fatal(err)
	}
	c, err := transport.New(transport.Options{
		BaseURL: "https://node.test", HTTPClient: &http.Client{Transport: roundTrip{h}}, TenantBearerToken: token,
		BucketID: n.BucketID(), ExpectedBucketFormat: &transport.BucketFormat{Layout: transport.BucketLayoutFlatV1, Encryption: transport.BucketEncryptionE2EE},
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err := c.ListBuckets(t.Context())
	if err != nil || len(list) != 1 || list[0].Encryption != transport.BucketEncryptionE2EE {
		t.Fatalf("list=%v error=%v", list, err)
	}
	bucket, err := c.GetBucket(t.Context())
	if err != nil || bucket.Format() != list[0].Format() {
		t.Fatalf("selected=%v error=%v", bucket, err)
	}
}
