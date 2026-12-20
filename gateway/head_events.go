package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/dewebprotocol/malt-client/nodeapi"
)

// headEvents sends one consistent Head and Bucket cursor on connect and
// after any ref changes. No reader owns a queue or holds the publication
// lock during a write. Slow clients pick up the latest value on reconnect.
func (h handler) headEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		reject(w, http.StatusMethodNotAllowed)
		return
	}
	if _, ok := w.(http.Flusher); !ok {
		reject(w, http.StatusServiceUnavailable)
		return
	}
	branch := r.URL.Query().Get("branch")
	controller := http.NewResponseController(w)
	send := func(event string, data []byte) bool {
		_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
		defer controller.SetWriteDeadline(time.Time{})
		_, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		return err == nil && controller.Flush() == nil
	}
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	expiry := time.NewTimer(2 * time.Minute)
	defer expiry.Stop()
	var changed <-chan struct{}
	started := false
	for {
		if changed == nil {
			head, revision, next, err := h.n.History.WatchHead(r.Context(), branch)
			if err != nil {
				if !started {
					failure(w, err)
				}
				return
			}
			changed = next
			if !started {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("X-Accel-Buffering", "no")
				started = true
			}
			data, err := json.Marshal(struct {
				nodeapi.ObservedHead
				RefsRevision uint64 `json:"refs_revision"`
			}{head, revision})
			if err != nil || !send("head", data) {
				return
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-expiry.C:
			return
		case <-changed:
			changed = nil
		case <-ping.C:
			if !send("ping", []byte("{}")) {
				return
			}
		}
	}
}
