package server

import (
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/stretchr/testify/assert"
)

// A notification goes out on a stream as one SSE event, handed to the
// encoder by pointer: a message handed over by value is copied to be
// addressed. A progress notification, and a list change tagged for the
// listen stream it rides.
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
		{"progress", func(x *postExchange) { x.write(progress) }, 15},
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
