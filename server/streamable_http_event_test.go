package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A notification goes out on a stream as one SSE event, handed to the
// encoder by pointer: a message handed over by value is copied to be
// addressed. A progress notification, its params written member by member
// into the encoder, and a list change tagged for the listen stream it rides.
func TestNotificationEventAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	progress := mcp.JSONRPCNotification{
		JSONRPC: mcp.JSONRPC_VERSION,
		Method:  "notifications/progress",
		Params:  mcp.NotificationParams{AdditionalFields: map[string]any{"progressToken": "p-1", "progress": 1, "total": 2}},
	}
	listChanged := mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Method: "notifications/tools/list_changed"}
	for _, tc := range []struct {
		name    string
		write   func(x *postExchange)
		ceiling float64
	}{
		{"progress", func(x *postExchange) { x.write(progress) }, 1},
		{"tagged list change", func(x *postExchange) { x.write(tagSubscription(listChanged, int64(7))) }, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newFlushableHTTPResponseWriter()
			x := &postExchange{w: w, canStream: true, upgraded: true, server: &StreamableHTTPServer{}}
			tc.write(x)
			assert.Contains(t, string(w.body), "event: message\ndata: {")
			allocs := testing.AllocsPerRun(1000, func() {
				w.body = w.body[:0]
				tc.write(x)
			})
			assert.LessOrEqual(t, allocs, tc.ceiling, "allocations per notification written as an event")
		})
	}
}

// forwarderStopper is a stream whose first flush, the flush of the
// forwarder's first event, panics: the forwarder stops there, and every
// notification queued after it waits for handlePost's drain.
type forwarderStopper struct {
	*flushableHTTPResponseWriter
	stopped chan struct{} // closed as the forwarder stops
	flushed bool
}

func (w *forwarderStopper) Flush() {
	if !w.flushed {
		w.flushed = true
		close(w.stopped)
		panic("the forwarder's first flush")
	}
}

// A notification queued while no forwarder writes goes out in handlePost's
// drain, after those already written and ahead of the response, handed to
// the encoder by pointer as the forwarder's are. The forwarder is stopped at
// its first event, so the same number is drained on every request.
func TestDrainedNotificationAllocations(t *testing.T) {
	const drained = 3
	progress := mcp.JSONRPCNotification{
		JSONRPC: mcp.JSONRPC_VERSION,
		Method:  "notifications/progress",
		Params:  mcp.NotificationParams{AdditionalFields: map[string]any{"progressToken": "p-1", "progress": 1, "total": 2}},
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var w *forwarderStopper
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false))
	srv.AddTool(mcp.NewTool("echo"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		notifications := ClientSessionFromContext(ctx).NotificationChannel()
		notifications <- progress
		select {
		case <-w.stopped:
		case <-ctx.Done():
			return nil, errors.New("the forwarder never flushed")
		}
		for range drained {
			notifications <- progress
		}
		return mcp.NewToolResultText("ok"), nil
	})
	h := NewStreamableHTTPServer(srv, WithStreamableHTTPLogger(slog.New(slog.DiscardHandler)))
	_, header := readOnceHTTP(t)
	hdr := header(true)
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}`)
	request := func() (*forwarderStopper, *HTTPRequest) {
		return &forwarderStopper{flushableHTTPResponseWriter: newFlushableHTTPResponseWriter(), stopped: make(chan struct{})},
			&HTTPRequest{Method: http.MethodPost, URL: &url.URL{Path: "/mcp"}, Header: hdr, Body: body, Context: ctx}
	}
	post := func() {
		var r *HTTPRequest
		w, r = request()
		h.Handle(w, r)
	}

	post()
	events := strings.Split(string(w.body), "event: message\ndata: ")
	require.Len(t, events, 1+1+drained+1, "the forwarder's event, the drained ones and the response")
	for _, event := range events[1 : 1+1+drained] {
		assert.Contains(t, event, `"method":"notifications/progress"`)
	}
	assert.Contains(t, events[len(events)-1], `"id":1,"result":{`)
	assert.Contains(t, events[len(events)-1], `"text":"ok"`)

	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	harness := testing.AllocsPerRun(1000, func() { _, _ = request() })
	total := testing.AllocsPerRun(1000, post)
	assert.LessOrEqual(t, total-harness, 49.0, "allocations in the server per tools/call that drains notifications")
}

// sseHeaders are the headers every stream is committed with.
var sseHeaders = http.Header{
	"Content-Type":      {"text/event-stream"},
	"Cache-Control":     {"no-cache"},
	"Connection":        {"keep-alive"},
	"X-Accel-Buffering": {"no"},
}

// A stream's header values share one allocation, each capped at its own
// value: a value middleware adds to one header goes into an allocation of
// its own, and leaves every other header as it was.
func TestSSEResponseHeadersAreEachTheirOwn(t *testing.T) {
	for added := range sseHeaders {
		t.Run(added, func(t *testing.T) {
			w := newFlushableHTTPResponseWriter()
			startSSEResponse(w)
			require.Equal(t, sseHeaders, w.Header())
			w.Header().Add(added, "added")
			for key, values := range sseHeaders {
				if key == added {
					values = append(slices.Clone(values), "added")
				}
				assert.Equal(t, values, w.Header()[key], key)
			}
		})
	}
}

// A stream's four header values are made in one allocation, not one each.
func TestSSEResponseHeaderAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	w := newFlushableHTTPResponseWriter()
	allocs := testing.AllocsPerRun(1000, func() {
		clear(w.header)
		startSSEResponse(w)
	})
	assert.LessOrEqual(t, allocs, 1.0, "allocations per stream's headers")
}
