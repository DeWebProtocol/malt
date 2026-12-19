package transport

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// StreamRefRevisions observes one bounded SSE connection. Each notification
// is a hint to fetch, never a ref cache update or an instruction to install.
func (c *Client) StreamRefRevisions(ctx context.Context, notify func(uint64)) error {
	if err := c.requireSelectedBucket(); err != nil {
		return err
	}
	if notify == nil {
		return fmt.Errorf("missing Bucket notification callback")
	}
	route := c.bucketRoute("/head/events")
	if c.SelectedBucketBranch() != "main" {
		route += "?branch=" + url.QueryEscape(c.SelectedBucketBranch())
	}
	u, err := c.endpoint(route)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	// Bound stalled proxies even if no headers or initial snapshot arrive.
	idle := time.AfterFunc(45*time.Second, cancel)
	defer idle.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.send(req, true)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return c.responseError(resp)
	}
	if media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || media != "text/event-stream" {
		return fmt.Errorf("unexpected Bucket event stream response")
	}
	return c.readRefEvents(ctx, resp.Body, func(revision uint64) {
		idle.Reset(45 * time.Second)
		if revision != 0 {
			notify(revision)
		}
	})
}

func (c *Client) readRefEvents(ctx context.Context, body io.Reader, receive func(uint64)) error {
	scanner := bufio.NewScanner(body)
	var event string
	var data strings.Builder
	var last uint64
	var size int
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Text()
		size += len(line) + 1
		if size > 64<<10 {
			return fmt.Errorf("Bucket event exceeds size limit")
		}
		if line != "" {
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				event = value
			case "data":
				data.WriteString(value)
				data.WriteByte('\n')
			}
			continue
		}
		switch event {
		case "head":
			var frame struct {
				BucketRef
				RefsRevision uint64 `json:"refs_revision"`
			}
			if err := json.Unmarshal([]byte(data.String()), &frame); err != nil || frame.RefsRevision == 0 || frame.RefsRevision < last {
				return fmt.Errorf("invalid Bucket ref notification")
			}
			if err := ValidateBucketHeadForBranch(c.bucketID, c.SelectedBucketBranch(), frame.BucketRef); err != nil {
				return err
			}
			if frame.RefsRevision != last {
				last = frame.RefsRevision
				receive(last)
			}
		case "ping":
			receive(0)
		}
		size, event = 0, ""
		data.Reset()
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if last == 0 || size != 0 {
		return io.ErrUnexpectedEOF
	}
	return ctx.Err()
}
