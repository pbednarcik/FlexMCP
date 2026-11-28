package server

import (
	"net/http"
	"slices"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A notification goes out on a stream as one SSE event, handed to the
// encoder by pointer: a message handed over by value is copied to be
// addressed. A progress notification, its params encoded from their own
// fields, and a list change tagged for the listen stream it rides.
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
		{"progress", func(x *postExchange) { x.write(progress) }, 13},
		{"tagged list change", func(x *postExchange) { x.write(tagSubscription(listChanged, int64(7))) }, 11},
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
