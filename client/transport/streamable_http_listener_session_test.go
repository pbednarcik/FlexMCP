package transport

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// The listener's stream is owed under the session its own GET went out
// under, not the one current when its headers arrive: with the GET's headers
// held until a second initialize has published S2, and before the listener's
// connection is cancelled for it, the answer to a message on that stream is
// dropped with a log line rather than posted under S2.
func TestStreamableHTTP_TheListenersAnswerIsOwedUnderItsGETsSession(t *testing.T) {
	var mu sync.Mutex
	var answers []string
	var sessions int
	var gets atomic.Int32
	getArrived, releaseGET := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodDelete:
			return
		case http.MethodGet:
			w.Header().Set("Content-Type", "text/event-stream")
			if gets.Add(1) == 1 {
				close(getArrived)
				select {
				case <-releaseGET:
				case <-r.Context().Done():
					return
				}
				fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"g-1\",\"method\":5}\n\n")
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case nil:
			mu.Lock()
			answers = append(answers, fmt.Sprint(body["id"])+" "+r.Header.Get(HeaderKeySessionID))
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		case string(mcp.MethodInitialize):
			mu.Lock()
			sessions++
			session := fmt.Sprintf("S%d", sessions)
			mu.Unlock()
			w.Header().Set(HeaderKeySessionID, session)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"protocolVersion":%q,"capabilities":{},"serverInfo":{"name":"s","version":"1"}}}`,
				body["id"], mcp.ProtocolVersion20251125)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	logs := &recordingHandler{}
	client, err := NewStreamableHTTP(server.URL, WithContinuousListening(), WithLogger(slog.New(logs)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	initializeOn(t, client) // S1: the listener's GET goes out under it, its headers held
	select {
	case <-getArrived:
	case <-time.After(readerHeldTimeout):
		t.Fatal("the listener's GET never arrived")
	}
	dropped := func() bool { return countLogged(logs, "owed under a session that has ended") > 0 }
	var fired atomic.Bool
	client.testHookSessionStarted = func() {
		if !fired.CompareAndSwap(false, true) {
			return
		}
		// S2 is current and the listener's connection not yet cancelled:
		// the GET's headers and its message arrive now.
		close(releaseGET)
		deadline := time.Now().Add(readerHeldTimeout)
		for !dropped() && time.Now().Before(deadline) {
			mu.Lock()
			n := len(answers)
			mu.Unlock()
			if n > 0 {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	response, err := client.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(5)), Method: string(mcp.MethodInitialize)})
	if err != nil || response.Error != nil {
		t.Fatalf("the second initialize failed: %v %v", err, response)
	}
	mu.Lock()
	got := slices.Clone(answers)
	mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("the answer owed under S1 on the listener's stream went out: %v", got)
	}
	if !dropped() {
		t.Fatalf("the answer owed under S1 was neither posted nor logged as dropped: %v", logs.logged())
	}
}
