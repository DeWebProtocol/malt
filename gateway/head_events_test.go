package gateway_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/storage/kv/memory"
)

type eventWriter struct {
	*httptest.ResponseRecorder
	afterFlush func()
}

func (w eventWriter) Flush() {
	w.ResponseRecorder.Flush()
	w.afterFlush()
}

// A change exactly during the initial flush must already be covered by the
// subscription. Main stays empty while another branch is created.
func TestHeadStreamOtherBranchDuringInitialFlush(t *testing.T) {
	store := memory.New()
	defer store.Close()
	c, h := fixture(t, store)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, "GET", "/v1/buckets/bkt_docs/head/events", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	flushes := 0
	h.ServeHTTP(eventWriter{w, func() {
		flushes++
		if flushes == 1 {
			_, err := c.CreateBucketBranch(ctx, "feature", "")
			requireOK(t, err)
		} else {
			cancel()
		}
	}}, r)
	body := w.Body.String()
	if flushes != 2 || w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" ||
		strings.Count(body, `"revision":0`) != 2 || !strings.Contains(body, `"refs_revision":1`) || !strings.Contains(body, `"refs_revision":2`) {
		t.Fatalf("lost branch update: %s", body)
	}
}
