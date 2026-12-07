package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// Close called from the caller's code on an answer sender's goroutine, here
// the header function of an answer's POST, returns within its bound: Close
// does not wait for the sender it is called on for ever.
func TestCloseFromAnAnswersHeaderFunctionReturns(t *testing.T) {
	ping := "data: {\"jsonrpc\":\"2.0\",\"id\":\"p-0\",\"method\":\"ping\"}\n\n"
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		t.Run(kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "event: endpoint\ndata: /message\n\nevent: message\n"+ping)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["method"] == "tools/call" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "%sdata: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{}}\n\n", ping, body["id"])
					return
				}
				w.WriteHeader(http.StatusAccepted)
			}))
			t.Cleanup(server.Close)
			var closer func() error
			var requests atomic.Int32
			closed := make(chan time.Duration, 1)
			headers := func(context.Context) map[string]string {
				if requests.Add(1) == 2 { // the answer's POST, on its sender
					start := time.Now()
					_ = closer()
					closed <- time.Since(start)
				}
				return nil
			}
			switch kind {
			case "Streamable HTTP":
				client, err := NewStreamableHTTP(server.URL, WithHTTPHeaderFunc(headers))
				if err != nil {
					t.Fatal(err)
				}
				closer = client.Close
				go func() {
					_, _ = client.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(int64(1)), Method: "tools/call"})
				}()
			default:
				client, err := NewSSE(server.URL+"/sse", WithHeaderFunc(headers))
				if err != nil {
					t.Fatal(err)
				}
				closer = client.Close
				// The ping may be answered, and Close called, before Start returns.
				if err := client.Start(t.Context()); err != nil && !errors.Is(err, ErrTransportClosed) {
					t.Fatal(err)
				}
			}
			select {
			case took := <-closed:
				if took > 2*closeAnswersTimeout {
					t.Fatalf("Close called on an answer's sender took %v; want its bound, %v", took.Round(time.Millisecond), closeAnswersTimeout)
				}
			case <-time.After(3 * closeAnswersTimeout):
				t.Fatal("Close called on an answer's sender never returned")
			}
		})
	}
}

// Past its bound Close cuts the senders still posting, and returns once they
// have ended, before the session's DELETE: none is left when it returns.
func TestStreamableHTTP_CloseReturnsOnceTheSendersItCutHaveEnded(t *testing.T) {
	labelGoroutines(t)
	var held atomic.Int32
	server := heldAnswerPOSTs(t, &held, func(string) bool { return true }, func(string) bool { return true })
	client, err := NewStreamableHTTP(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	const streams = 4
	calls := make(chan error, streams)
	for i := 1; i <= streams; i++ {
		go func() { calls <- sendCall(t.Context(), client, int64(i)) }()
	}
	waitUntil(t, func() bool { return held.Load() == streams },
		func() string { return fmt.Sprintf("the server holds %d answers' POSTs; want %d", held.Load(), streams) })
	closeWithin(t, client, 2*closeAnswersTimeout)
	if n := framesIn(t, "(*StreamableHTTP).sendReaderAnswers+"); n != 0 {
		t.Fatalf("%d answer senders Close cut were still running when it returned", n)
	}
	// A call's outcome is settled when Close begins: its result if the reader
	// had queued it, else an error Close caused, which is ErrTransportClosed.
	for range streams {
		if err := <-calls; err != nil && !errors.Is(err, ErrTransportClosed) {
			t.Fatalf("a call Close ended returned %v; want its result or ErrTransportClosed", err)
		}
	}
}
