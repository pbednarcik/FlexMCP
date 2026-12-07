package transport

import (
	"context"
	"encoding/json"
	"errors"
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
// until release is closed; with holdHeaders set, it holds the stream's
// headers instead.
type sessionsServer struct {
	messages    []string
	hold        string
	holdHeaders bool
	held        chan struct{}
	release     chan struct{}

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
		if s.holdHeaders {
			close(s.held)
			select {
			case <-s.release:
			case <-r.Context().Done():
				return
			}
		}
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
// its stream's request went out under: a server numbers its requests within
// a session, so under the next one the answer would answer another request
// of the server's, or none. An answer whose session has ended by the time it
// is sent is dropped, with a log line, whether a handler made it or the
// reader, and however long the server held the stream's headers.
func TestStreamableHTTP_AnAnswerOwedUnderAnEndedSessionIsDropped(t *testing.T) {
	for _, tt := range []struct {
		name     string
		messages []string
		// hold is the answer the server holds until the session has changed;
		// "" holds none. headersHeld holds the stream's headers instead.
		hold        string
		headersHeld bool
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
		{name: "an answer on a stream whose headers came under the next session", messages: []string{
			`{"jsonrpc":"2.0","id":"srv-1","method":5}`,
		}, headersHeld: true, dropped: "srv-1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := &sessionsServer{messages: tt.messages, hold: tt.hold, holdHeaders: tt.headersHeld, held: make(chan struct{}), release: make(chan struct{})}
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
			// A stream whose headers are held opens once they are released, so
			// its call is ended after that; the others before.
			if !tt.headersHeld {
				cancel()
				if err := <-callDone; !errors.Is(err, context.Canceled) {
					t.Fatalf("the cancelled call returned %v; want context.Canceled", err)
				}
			}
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
			if tt.headersHeld {
				cancel()
				if err := <-callDone; !errors.Is(err, context.Canceled) {
					t.Fatalf("the cancelled call returned %v; want context.Canceled", err)
				}
			}
		})
	}
}

// An initialize's request goes out under no session, but the response's
// headers bring one, and the messages on its stream are owed under it: the
// answer to a message there goes out under the session the initialize
// started.
func TestStreamableHTTP_AnAnswerOnAnInitializesStreamGoesUnderItsSession(t *testing.T) {
	answers := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case nil:
			answers <- fmt.Sprint(body["id"]) + " " + r.Header.Get(HeaderKeySessionID)
			w.WriteHeader(http.StatusAccepted)
		case string(mcp.MethodInitialize):
			w.Header().Set(HeaderKeySessionID, "S1")
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"srv-1\",\"method\":5}\n\n")
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{\"protocolVersion\":%q,\"capabilities\":{},\"serverInfo\":{\"name\":\"s\",\"version\":\"1\"}}}\n\n",
				body["id"], mcp.ProtocolVersion20251125)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	logs := &recordingHandler{}
	client, err := NewStreamableHTTP(server.URL, WithLogger(slog.New(logs)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	initializeOn(t, client)
	select {
	case answer := <-answers:
		if answer != "srv-1 S1" {
			t.Fatalf("the server got the answer as %q; want it under S1, the session the initialize started", answer)
		}
	case <-time.After(readerHeldTimeout):
		t.Fatalf("the message on the initialize's stream was never answered; logged %v", logs.logged())
	}
}

// A server numbers a stream's event ids within a session (SEP-1699), so a
// stream it ended before the response is resumed only under the session the
// request went out under: once the caller has started another, the call
// fails rather than resume the stream under the other with its event id.
func TestStreamableHTTP_AStreamIsResumedOnlyUnderItsOwnSession(t *testing.T) {
	var mu sync.Mutex
	var resumes []string // "session last-event-id"
	sessions := 0
	written, reinitialized := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			mu.Lock()
			resumes = append(resumes, r.Header.Get(HeaderKeySessionID)+" "+r.Header.Get("Last-Event-ID"))
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n")
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case string(mcp.MethodInitialize):
			mu.Lock()
			sessions++
			w.Header().Set(HeaderKeySessionID, fmt.Sprintf("S%d", sessions))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"protocolVersion":%q,"capabilities":{},"serverInfo":{"name":"s","version":"1"}}}`,
				body["id"], mcp.ProtocolVersion20251125)
		case "tools/call":
			// The stream's headers come once S2 is current; it primes a
			// resume and ends.
			close(written)
			select {
			case <-reinitialized:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "id: e1\nretry: 10\ndata:\n\n")
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewStreamableHTTP(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	initializeOn(t, client)
	ctx, cancel := context.WithTimeout(t.Context(), readerHeldTimeout)
	defer cancel()
	callDone := callTool(ctx, t, client)
	select {
	case <-written:
	case <-ctx.Done():
		t.Fatal("the call never reached the server")
	}
	initializeOn(t, client) // the session changes to S2
	close(reinitialized)

	err = <-callDone
	mu.Lock()
	defer mu.Unlock()
	if len(resumes) > 0 {
		t.Fatalf("the stream opened under S1 was resumed as %v; want no resume once S2 is current", resumes)
	}
	if err == nil || ctx.Err() != nil {
		t.Fatalf("the call ended with %v; want it failed at once, its stream's session no longer current", err)
	}
}
