package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// answeringSSEServer is a legacy HTTP+SSE server. Its stream names the
// endpoint, carries first, and then answers each request the client posts
// with the server messages of before followed by the request's result; with
// endAfter set, the stream ends after first. Every answer the client posts
// to a server message is sent on answers by its id, and its POST is held,
// when held says so, until release is closed. Each stream has a channel of
// its own and the newest is sent to, as a server's session would be: a stream
// whose client has gone, and whose end the server has not seen yet, takes
// none of the next stream's messages.
type answeringSSEServer struct {
	first, before []string
	endAfter      bool
	held          func(id string) bool
	release       chan struct{}
	answers       chan string

	once   sync.Once
	mu     sync.Mutex
	stream chan string
}

func newAnsweringSSEServer(t *testing.T, s *answeringSSEServer) *httptest.Server {
	t.Helper()
	if s.release == nil {
		s.release = make(chan struct{})
	}
	if s.answers == nil {
		s.answers = make(chan string, 256)
	}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	t.Cleanup(s.releaseAnswers)
	return server
}

// releaseAnswers lets every held answer through.
func (s *answeringSSEServer) releaseAnswers() { s.once.Do(func() { close(s.release) }) }

func (s *answeringSSEServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		stream := make(chan string, 64)
		s.mu.Lock()
		s.stream = stream
		s.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: endpoint\ndata: /message\n\n")
		for _, message := range s.first {
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", message)
		}
		w.(http.Flusher).Flush()
		if s.endAfter {
			return
		}
		for {
			select {
			case message := <-stream:
				fmt.Fprintf(w, "event: message\ndata: %s\n\n", message)
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
		}
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body["method"] == nil {
		id := fmt.Sprint(body["id"])
		s.answers <- id
		if s.held != nil && s.held(id) {
			select {
			case <-s.release:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if id, isRequest := body["id"]; isRequest {
		s.mu.Lock()
		stream := s.stream
		s.mu.Unlock()
		for _, message := range s.before {
			stream <- message
		}
		stream <- fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":{"tools":[]}}`, id)
	}
	w.WriteHeader(http.StatusAccepted)
}

// pings is n server pings, with ids from p-0.
func pings(n int) []string {
	lines := make([]string, n)
	for i := range lines {
		lines[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":"p-%d","method":"ping"}`, i)
	}
	return lines
}

// startSSE is an SSE transport started against server, closed at cleanup.
func startSSE(t *testing.T, server *httptest.Server, options ...ClientOption) *SSE {
	t.Helper()
	client, err := NewSSE(server.URL+"/sse", options...)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// listTools sends a request on client, the answer to it coming on the
// stream, and returns its error once it is answered.
func listTools(t *testing.T, client *SSE) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := client.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(int64(7)), Method: "tools/list"})
		done <- err
	}()
	return done
}

// The answers the reader owes the server are posted beside it: a server slow
// to take the answer to a ping holds no response behind it on the one stream
// every response comes on.
func TestSSE_AServerSlowToTakeAnAnswerDoesNotHoldTheStream(t *testing.T) {
	server := &answeringSSEServer{before: pings(1), held: func(string) bool { return true }}
	client := startSSE(t, newAnsweringSSEServer(t, server))

	done := listTools(t, client)
	select {
	case <-server.answers:
	case <-time.After(readerHeldTimeout):
		t.Fatal("the ping was never answered")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the call failed: %v", err)
		}
	case <-time.After(readerHeldTimeout):
		t.Fatal("the response waited behind an answer the server has not taken")
	}
}

// The reader's answers go one at a time, in the order read, and only
// maxReaderAnswersQueued wait behind the one being posted: past them the
// reader waits for room, so no answer is dropped, a ping's included.
func TestSSE_TheAnswersGoInOrderAndAreBounded(t *testing.T) {
	// The first answer is held, the bound's worth fit behind it, one more
	// waits for room, and the response is read after them.
	const sent = 1 + maxReaderAnswersQueued + 1
	server := &answeringSSEServer{before: pings(sent), held: func(string) bool { return true }}
	client := startSSE(t, newAnsweringSSEServer(t, server))

	done := listTools(t, client)
	var got []string
	select {
	case id := <-server.answers:
		got = append(got, id)
	case <-time.After(readerHeldTimeout):
		t.Fatal("no ping was answered")
	}
	select {
	case err := <-done:
		t.Fatalf("the response was read past a full queue of %d answers; the call returned %v", maxReaderAnswersQueued, err)
	case <-time.After(100 * time.Millisecond):
	}

	server.releaseAnswers()
	for len(got) < sent {
		select {
		case id := <-server.answers:
			got = append(got, id)
		case <-time.After(readerHeldTimeout):
			t.Fatalf("%d of %d pings were answered; want none dropped", len(got), sent)
		}
	}
	for i, id := range got {
		if id != fmt.Sprintf("p-%d", i) {
			t.Fatalf("the pings were answered in the order %v; want the order read", got)
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("the call failed: %v", err)
	}
}

// The answers queued before Close are owed, so Close posts them before it
// ends the stream: a ping read just before the call's response is answered
// though the caller closes the transport at once.
func TestSSE_CloseSendsTheAnswersQueuedBeforeIt(t *testing.T) {
	const rounds = 50
	server := &answeringSSEServer{before: pings(1)}
	httpServer := newAnsweringSSEServer(t, server)
	hc := portSparingClient(t, 8)
	for range rounds {
		client, err := NewSSE(httpServer.URL+"/sse", WithHTTPClient(hc))
		if err != nil {
			t.Fatal(err)
		}
		if err := client.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-listTools(t, client); err != nil {
			t.Fatal(err)
		}
		_ = client.Close()
	}
	if n := len(server.answers); n != rounds {
		t.Errorf("the server got %d of %d answers before Close returned; want every answer queued before Close", n, rounds)
	}
}

// The answers read before the stream's end are owed, so they are posted
// before the end is settled, which cuts short every POST still under way. The server here ends the
// stream once the ping's answer is under way, and takes the answer only a
// while after the end.
func TestSSE_TheAnswersReadBeforeTheStreamsEndAreSent(t *testing.T) {
	const rounds = 10
	for round := range rounds {
		answering, ended := make(chan struct{}), make(chan struct{})
		taken := make(chan struct{}, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				defer close(ended)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "event: endpoint\ndata: /message\n\n")
				fmt.Fprintf(w, "event: message\ndata: %s\n\n", pings(1)[0])
				w.(http.Flusher).Flush()
				select {
				case <-answering:
				case <-r.Context().Done():
				}
				return
			}
			// Read to its end, the request's context ends when the client
			// gives the answer up.
			_, _ = io.Copy(io.Discard, r.Body)
			close(answering)
			<-ended
			select {
			case <-time.After(100 * time.Millisecond):
			case <-r.Context().Done():
				return // the client gave the answer up
			}
			taken <- struct{}{}
			w.WriteHeader(http.StatusAccepted)
		}))
		client, err := NewSSE(server.URL + "/sse")
		if err != nil {
			t.Fatal(err)
		}
		lost := make(chan struct{})
		client.SetConnectionLostHandler(func(error) { close(lost) })
		if err := client.Start(t.Context()); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		select {
		case <-lost:
		case <-time.After(readerHeldTimeout):
			t.Fatalf("round %d: the stream's end was never reported", round)
		}
		_ = client.Close()
		server.Close()
		select {
		case <-taken:
		default:
			t.Fatalf("round %d: the answer to the ping before the stream's end was cut short by the end", round)
		}
	}
}

// An answer owed on a stream a later Start has replaced is dropped: the
// endpoint it would go to now is the later stream's, where the server
// numbers its requests afresh.
func TestSSE_AnAnswerOwedOnAReplacedStreamIsDropped(t *testing.T) {
	server := &answeringSSEServer{}
	httpServer := newAnsweringSSEServer(t, server)
	client, err := NewSSE(httpServer.URL + "/sse")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.attempt.Store(2)
	client.handleSSEEvent("endpoint", []byte("/message"), make(chan struct{}), &sync.Once{}, 2)

	client.answer(1, NewJSONRPCResultResponse(mcp.NewRequestId("replaced"), json.RawMessage(`{}`)))
	client.answer(2, NewJSONRPCResultResponse(mcp.NewRequestId("current"), json.RawMessage(`{}`)))
	// The answers go in the order queued, so the first to arrive tells.
	select {
	case id := <-server.answers:
		if id != "current" {
			t.Fatalf("the server got the answer to %s, owed on a stream that was replaced", id)
		}
	case <-time.After(readerHeldTimeout):
		t.Fatal("the answer owed on the current stream never arrived")
	}
}

// An answer owed on one attempt's stream goes to that attempt's endpoint even
// when a later Start publishes its own between the answer's check and its
// POST: the check and the endpoint are read together, as an attempt
// publishes its endpoint, so the answer never reaches a stream where the
// server numbers its requests afresh.
func TestSSE_AnAnswerGoesToTheEndpointOfItsOwnAttempt(t *testing.T) {
	paths := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.Path
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	client, err := NewSSE(server.URL + "/sse")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	client.attempt.Store(1)
	client.handleSSEEvent("endpoint", []byte("/message1"), make(chan struct{}), &sync.Once{}, 1)
	var once sync.Once
	client.testHookAnswerChecked = func() {
		once.Do(func() {
			client.attempt.Store(2)
			client.handleSSEEvent("endpoint", []byte("/message2"), make(chan struct{}), &sync.Once{}, 2)
		})
	}

	client.answer(1, NewJSONRPCResultResponse(mcp.NewRequestId("owed-on-1"), json.RawMessage(`{}`)))
	select {
	case path := <-paths:
		if path != "/message1" {
			t.Fatalf("the answer owed on attempt 1 went to %s, the endpoint of attempt 2", path)
		}
	case <-time.After(readerHeldTimeout):
		t.Fatal("the answer never reached the server")
	}
}

// Close ends the answer sender and a reader waiting for room in a full queue
// of answers the server never takes: neither is left behind, and each drops
// what it holds with a log line.
func TestSSE_CloseEndsTheSenderAndAReaderWaitingForRoom(t *testing.T) {
	labelGoroutines(t)
	server := &answeringSSEServer{before: pings(1 + maxReaderAnswersQueued + 8), held: func(string) bool { return true }}
	logs := &recordingHandler{}
	client := startSSE(t, newAnsweringSSEServer(t, server), WithSSELogger(slog.New(logs)))
	done := listTools(t, client)
	select {
	case <-server.answers:
	case <-time.After(readerHeldTimeout):
		t.Fatal("no ping was answered")
	}
	waitForFrames(t, "(*SSE).answer+", 1, "no reader waits for room in the queue")

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = client.Close()
	}()
	select {
	case <-closed:
	case <-time.After(readerHeldTimeout):
		t.Fatal("Close did not return")
	}
	waitForFrames(t, "(*SSE).answer+", 0, "the reader waiting for room outlived Close")
	waitForFrames(t, "(*SSE).sendAnswers+", 0, "the sender outlived Close")
	if err := <-done; err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("the call ended with %v; want it cut short by Close", err)
	}
	for _, line := range []string{droppedAtClose, droppedPastCloseBound} {
		if !slices.ContainsFunc(logs.logged(), func(m string) bool { return strings.Contains(m, line) }) {
			t.Errorf("no %q line was logged; logged %v", line, logs.logged())
		}
	}
}

// droppedPastCloseBound is the log line of the answers still queued once
// Close's wait for them has ended.
const droppedPastCloseBound = "Close's wait has ended, dropping the answers still queued"

// Close refuses a request from its start, and fails those waiting for their
// answer, before it waits for the answers queued before it, as Streamable
// HTTP does: no request goes out while Close posts them, none waits for
// Close's bound, and the answer to a message read meanwhile is dropped.
func TestSSE_CloseRefusesRequestsBeforeItPostsTheAnswersQueued(t *testing.T) {
	labelGoroutines(t)
	answered := make(chan string, 4)
	sent := make(chan string, 8)
	release, late := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: endpoint\ndata: /message\n\nevent: message\ndata: %s\n\n", pings(1)[0])
			w.(http.Flusher).Flush()
			select {
			case <-late:
				fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":\"late\",\"method\":\"ping\"}\n\n")
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
			}
			<-r.Context().Done()
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["method"] == nil {
			answered <- fmt.Sprint(body["id"])
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		} else {
			sent <- fmt.Sprint(body["method"]) // answered never
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	logs := &recordingHandler{}
	client := startSSE(t, server, WithSSELogger(slog.New(logs)))
	select {
	case <-answered:
	case <-time.After(readerHeldTimeout):
		t.Fatal("the ping was never answered")
	}
	waiting := listTools(t, client)
	select {
	case <-sent:
	case <-time.After(readerHeldTimeout):
		t.Fatal("the request never reached the server")
	}

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = client.Close()
	}()
	waitForFrames(t, "(*SSE).flushAnswers+", 1, "Close never waited for the answer queued before it")
	select {
	case err := <-waiting:
		if !errors.Is(err, ErrTransportClosed) {
			t.Errorf("the waiting call ended with %v; want ErrTransportClosed", err)
		}
	case <-time.After(closeAnswersTimeout / 4):
		t.Error("the call waiting for its answer still waits while Close posts the answers queued")
	}
	ctx, cancel := context.WithTimeout(t.Context(), closeAnswersTimeout/4)
	defer cancel()
	if _, err := client.SendRequest(ctx, JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(int64(8)), Method: "tools/list"}); !errors.Is(err, ErrTransportClosed) {
		t.Errorf("a request made while Close posts the answers ended with %v; want ErrTransportClosed", err)
	}
	if err := client.SendNotification(t.Context(), mcp.JSONRPCNotification{JSONRPC: "2.0", Method: "notifications/progress"}); !errors.Is(err, ErrTransportClosed) {
		t.Errorf("a notification sent while Close posts the answers ended with %v; want ErrTransportClosed", err)
	}
	select {
	case method := <-sent:
		t.Errorf("the server got %s while Close posted the answers; want nothing sent once Close has begun", method)
	default:
	}
	close(late)
	deadline := time.Now().Add(readerHeldTimeout)
	for !slices.ContainsFunc(logs.logged(), func(m string) bool { return strings.Contains(m, droppedAtClose) }) {
		if time.Now().After(deadline) {
			t.Fatalf("the answer to a ping read while Close posted the answers was not dropped; logged %v", logs.logged())
		}
		time.Sleep(time.Millisecond)
	}
	<-closed
}
