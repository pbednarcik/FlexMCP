package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// However a stream's reader ends, by its notification handler panicking or
// calling runtime.Goexit after it queued an answer, or with every answer's
// POST panicking in the header function, the stream's sender ends with the
// stream, posting what was queued, and gives back any slot it lingered in.
func TestStreamableHTTP_ASenderEndsWithItsReaderHoweverTheReaderEnds(t *testing.T) {
	const calls = 3 * maxReaderAnswersQueued
	for _, mode := range []string{"handler panics", "handler calls Goexit", "header function panics"} {
		t.Run(mode, func(t *testing.T) {
			labelGoroutines(t)
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				switch body["method"] {
				case nil:
					posts.Add(1)
					w.WriteHeader(http.StatusAccepted)
				case "tools/call":
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"m-%v\",\"method\":5}\n\n", body["id"])
					fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\n\n")
					fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{}}\n\n", body["id"])
				default:
					w.WriteHeader(http.StatusAccepted)
				}
			}))
			t.Cleanup(server.Close)
			var opts []StreamableHTTPCOption
			if mode == "header function panics" {
				opts = append(opts, WithHTTPHeaderFunc(func(context.Context) map[string]string {
					buf := make([]byte, 8192)
					if strings.Contains(string(buf[:runtime.Stack(buf, false)]), "sendReaderAnswers") {
						panic("the header function panics")
					}
					return nil
				}))
			}
			client, err := NewStreamableHTTP(server.URL, opts...)
			if err != nil {
				t.Fatal(err)
			}
			client.SetNotificationHandler(func(mcp.JSONRPCNotification) {
				switch mode {
				case "handler panics":
					panic("the notification handler panics")
				case "handler calls Goexit":
					runtime.Goexit()
				}
			})
			for i := 1; i <= calls; i++ {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				_ = sendCall(ctx, client, int64(i))
				cancel()
			}
			want := int32(calls)
			if mode == "header function panics" {
				want = 0
			}
			waitUntil(t, func() bool {
				return framesIn(t, "(*StreamableHTTP).sendReaderAnswers+") == 0 && len(client.lingerSlots) == 0 && posts.Load() == want
			}, func() string {
				return fmt.Sprintf("%d senders alive, %d slots taken and %d answers posted after %d calls; want none, none and %d",
					framesIn(t, "(*StreamableHTTP).sendReaderAnswers+"), len(client.lingerSlots), posts.Load(), calls, want)
			})
			closeWithin(t, client, closeAnswersTimeout/2)
		})
	}
}
