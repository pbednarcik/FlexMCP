package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// answerPanicChild names the transport TestAnswerPanicChildProcess runs, in
// a child process of this test binary: a panic nothing recovers ends the
// process, so the test that provokes one runs it in a process of its own.
const answerPanicChild = "FLEXMCP_ANSWER_PANIC_CHILD"

// answerPanicSurvived is what the child prints once the answer after the
// one whose POST panicked has reached the server.
const answerPanicSurvived = "the answer after the panic reached the server"

// A caller's callback that panics while an answer to a server message is
// posted, here the header function, is contained as on each goroutine of the
// transport's that runs a callback registered on it, NewIO's streams and the
// stderr Writer aside (callContained): the process lives on, and the stream's
// next answer is still posted.
func TestAPanicInAnAnswersPostIsContained(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*readerHeldTimeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAnswerPanicChildProcess$", "-test.count=1")
			cmd.Env = append(os.Environ(), answerPanicChild+"="+kind)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), answerPanicSurvived) {
				first, _, _ := strings.Cut(string(out), "\n\n")
				t.Fatalf("a panic in an answer's POST ended the process, or the answer after it was lost: %v\n%.2000s", err, first)
			}
		})
	}
}

// TestAnswerPanicChildProcess is the child TestAPanicInAnAnswersPostIsContained
// runs; without answerPanicChild in its environment it does nothing. The
// server sends two pings; the header function panics on the first answer's
// POST, the second request of the transport's.
func TestAnswerPanicChildProcess(t *testing.T) {
	kind := os.Getenv(answerPanicChild)
	if kind == "" {
		return
	}
	pingsEvents := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":\"p-0\",\"method\":\"ping\"}\n\n" +
		"event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":\"p-1\",\"method\":\"ping\"}\n\n"
	answered := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: endpoint\ndata: /message\n\n"+pingsEvents)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case nil:
			answered <- fmt.Sprint(body["id"])
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "%sdata: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{}}\n\n", pingsEvents, body["id"])
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer server.Close()
	var requests atomic.Int32
	panicked := make(chan struct{})
	headers := func(context.Context) map[string]string {
		if requests.Add(1) == 2 {
			close(panicked)
			panic("the header function panics")
		}
		return nil
	}
	switch kind {
	case "Streamable HTTP":
		client, err := NewStreamableHTTP(server.URL, WithHTTPHeaderFunc(headers))
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		if _, err := client.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(int64(1)), Method: "tools/call"}); err != nil {
			t.Fatal(err)
		}
	default:
		client, err := NewSSE(server.URL+"/sse", WithHeaderFunc(headers))
		if err != nil {
			t.Fatal(err)
		}
		// Closed before the server, whose stream it holds open.
		defer client.Close()
		if err := client.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-panicked:
	case <-time.After(readerHeldTimeout):
		t.Fatal("the header function was never called for an answer")
	}
	for {
		select {
		case id := <-answered:
			if id != "p-1" {
				continue
			}
			fmt.Println(answerPanicSurvived)
			return
		case <-time.After(readerHeldTimeout):
			t.Fatal("the answer after the panic never reached the server")
		}
	}
}
