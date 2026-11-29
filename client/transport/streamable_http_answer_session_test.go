package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// sessionsServer is a server of the earlier revisions that starts session Sn
// on the nth initialize, and answers a tools/call with a stream of messages
// that stays open. It records every answer the client posts, with the
// session it went under, and holds the POST of the answer to hold, if any,
// until release is closed.
type sessionsServer struct {
	messages []string
	hold     string
	held     chan struct{}
	release  chan struct{}

	mu       sync.Mutex
	sessions int
	answers  []string // "id session"
}

func (s *sessionsServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch body["method"] {
	case nil:
		id := fmt.Sprint(body["id"])
		s.mu.Lock()
		s.answers = append(s.answers, id+" "+r.Header.Get(HeaderKeySessionID))
		s.mu.Unlock()
		if id == s.hold {
			close(s.held)
			select {
			case <-s.release:
			case <-r.Context().Done():
			}
		}
		w.WriteHeader(http.StatusAccepted)
	case string(mcp.MethodInitialize):
		s.mu.Lock()
		s.sessions++
		session := fmt.Sprintf("S%d", s.sessions)
		s.mu.Unlock()
		w.Header().Set(HeaderKeySessionID, session)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"protocolVersion":%q,"capabilities":{},"serverInfo":{"name":"s","version":"1"}}}`,
			body["id"], mcp.ProtocolVersion20251125)
	case "tools/call":
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, message := range s.messages {
			fmt.Fprintf(w, "data: %s\n\n", message)
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	default:
		w.WriteHeader(http.StatusAccepted)
	}
}

func (s *sessionsServer) posted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.answers)
}

// An answer is owed under the session of the message it answers, the one
// current when its stream opened: a server numbers its requests within a
// session, so under the next one the answer would answer another request of
// the server's, or none. An answer whose session has ended by the time it is
// sent is dropped, with a log line, whether a handler made it or the reader.
func TestStreamableHTTP_AnAnswerOwedUnderAnEndedSessionIsDropped(t *testing.T) {
	for _, tt := range []struct {
		name     string
		messages []string
		// hold is the answer the server holds until the session has changed;
		// "" holds none.
		hold string
		// dropped is the answer that must not go out under the new session.
		dropped string
		// handler is the client's; it returns once release is closed.
		handler bool
	}{
		{name: "a handler's answer", messages: []string{`{"jsonrpc":"2.0","id":"srv-1","method":"ping"}`},
			dropped: "srv-1", handler: true},
		{name: "an answer the reader queued", messages: []string{
			`{"jsonrpc":"2.0","id":"srv-1","method":5}`, `{"jsonrpc":"2.0","id":"srv-2","method":5}`,
		}, hold: "srv-1", dropped: "srv-2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := &sessionsServer{messages: tt.messages, hold: tt.hold, held: make(chan struct{}), release: make(chan struct{})}
			httpServer := httptest.NewServer(server)
			t.Cleanup(httpServer.Close)
			logs := &recordingHandler{}
			client, err := NewStreamableHTTP(httpServer.URL, WithLogger(slog.New(logs)))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			release := make(chan struct{})
			started := make(chan struct{})
			if tt.handler {
				client.SetRequestHandler(func(_ context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
					close(started)
					<-release
					return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{}`)), nil
				})
			} else {
				started = server.held
				release = server.release
			}
			initializeOn(t, client)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			callDone := callTool(ctx, t, client)
			select {
			case <-started:
			case <-time.After(readerHeldTimeout):
				t.Fatalf("the server's message was never served; the server got %v", server.posted())
			}

			initializeOn(t, client) // the session changes to S2
			cancel()
			<-callDone
			close(release)

			deadline := time.Now().Add(readerHeldTimeout)
			for {
				for _, answer := range server.posted() {
					if answer == tt.dropped+" S2" {
						t.Fatalf("the answer to %s, owed under session S1, went out under S2; the server got %v", tt.dropped, server.posted())
					}
				}
				if slices.ContainsFunc(logs.logged(), func(m string) bool { return strings.Contains(m, "owed under a session that has ended") }) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the answer to %s was never dropped; the server got %v", tt.dropped, server.posted())
				}
				time.Sleep(time.Millisecond)
			}
			if posted := server.posted(); slices.ContainsFunc(posted, func(a string) bool { return strings.HasPrefix(a, tt.dropped+" ") }) {
				t.Errorf("the answer to %s went out though it was dropped: %v", tt.dropped, posted)
			}
		})
	}
}
