package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// readerHeldTimeout bounds the wait for a stream to read on; it is only
// reached when the stream's reader is held.
const readerHeldTimeout = 5 * time.Second

// heldAnswersServer is a Streamable HTTP server of the earlier revisions that
// answers a tools/call with a stream: each of messages, then a notification,
// then, once more is closed, each of later and a second notification, then
// the call's result once end is closed. It takes every answer the client
// POSTs, sends it on answers, and holds the POST until release is closed.
func heldAnswersServer(t *testing.T, messages, later []string, more, end, release <-chan struct{}, answers chan<- map[string]any) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch body["method"] {
		case nil:
			answers <- body
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			write := func(lines []string) {
				for _, line := range lines {
					fmt.Fprintf(w, "data: %s\n\n", line)
				}
				fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{\"level\":\"info\",\"data\":\"read on\"}}\n\n")
				w.(http.Flusher).Flush()
			}
			write(messages)
			for _, wait := range []<-chan struct{}{more, end} {
				select {
				case <-wait:
				case <-r.Context().Done():
					return
				}
				if wait == more {
					write(later)
				}
			}
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{\"content\":[]}}\n\n", body["id"])
			w.(http.Flusher).Flush()
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// The answers a stream's reader owes the server itself, a refusal past the
// bound and the answers to a message that is not a request it can serve, are
// sent beside the reader: a server slow to take one does not hold its own
// stream, and the messages behind it, for as long as the answer's bound.
func TestStreamableHTTP_AServerSlowToTakeAnAnswerDoesNotHoldItsStream(t *testing.T) {
	ping := `{"jsonrpc":"2.0","id":"srv-1","method":"ping"}`
	for _, tt := range []struct {
		name    string
		message string
		code    int
		// setup makes the client answer message itself.
		setup func(client *StreamableHTTP)
	}{
		{name: "past the bound", message: ping, code: mcp.INTERNAL_ERROR, setup: func(client *StreamableHTTP) {
			client.serverRequests.Store(maxServerRequestsInFlight)
			client.SetRequestHandler(func(_ context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
				t.Error("a request past the bound was served")
				return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{}`)), nil
			})
		}},
		{name: "no handler", message: ping, code: mcp.METHOD_NOT_FOUND, setup: func(*StreamableHTTP) {}},
		{name: "method not a string", message: `{"jsonrpc":"2.0","id":"srv-1","method":5}`, code: mcp.INVALID_REQUEST},
		{name: "id unreadable", message: `{"jsonrpc":"2.0","id":null,"method":"ping"}`, code: mcp.INVALID_REQUEST},
		{name: "not JSON-RPC 2.0", message: `{"jsonrpc":"1.0","id":"srv-1","method":"ping"}`, code: mcp.INVALID_REQUEST},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			more, end, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			answers := make(chan map[string]any, 4)
			server := heldAnswersServer(t, []string{tt.message}, nil, more, end, release, answers)
			t.Cleanup(func() { close(release) })
			client, err := NewStreamableHTTP(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			notified := make(chan struct{}, 2)
			client.SetNotificationHandler(func(mcp.JSONRPCNotification) { notified <- struct{}{} })
			if tt.setup != nil {
				tt.setup(client)
			} else {
				client.SetRequestHandler(func(_ context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
					t.Errorf("message %s reached the handler", tt.message)
					return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{}`)), nil
				})
			}
			ctx, cancel := context.WithTimeout(t.Context(), readerHeldTimeout)
			defer cancel()

			callDone := callTool(ctx, t, client)

			select {
			case answer := <-answers:
				if code := errorCode(answer); code != tt.code {
					t.Errorf("the answer has code %d, want %d: %v", code, tt.code, answer)
				}
			case <-ctx.Done():
				t.Fatal("the message was never answered")
			}
			select {
			case <-notified:
			case <-ctx.Done():
				t.Fatal("the stream's reader was held by an answer the server has not taken; want it to read on")
			}
			close(more)
			close(end)
			if err := <-callDone; err != nil {
				t.Fatalf("the call failed: %v", err)
			}
		})
	}
}

// The answers the readers owe are sent one at a time, in the order read, and
// only maxReaderAnswersQueued wait behind the one being sent: past them a
// reader waits for room. No answer is dropped, and only a server that leaves
// its answers untaken slows its stream.
func TestStreamableHTTP_TheAnswersReadersOweGoInOrderAndAreBounded(t *testing.T) {
	const sent = maxReaderAnswersQueued + 3
	invalid := func(name string, n int) []string {
		lines := make([]string, n)
		for i := range lines {
			lines[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":"%s-%d","method":5}`, name, i)
		}
		return lines
	}
	more, end, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	answers := make(chan map[string]any, 2*sent)
	server := heldAnswersServer(t, invalid("first", sent), invalid("later", 1), more, end, release, answers)
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	client, err := NewStreamableHTTP(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	notified := make(chan struct{}, 2)
	client.SetNotificationHandler(func(mcp.JSONRPCNotification) { notified <- struct{}{} })
	ctx, cancel := context.WithTimeout(t.Context(), readerHeldTimeout)
	defer cancel()

	callDone := callTool(ctx, t, client)

	// The server holds the first answer, the bound's worth queue behind it,
	// and the reader waits for room, so it has read nothing past them.
	var got []any
	select {
	case answer := <-answers:
		got = append(got, answer["id"])
	case <-ctx.Done():
		t.Fatal("no answer reached the server")
	}
	client.startReaderAnswers.Do(func() {}) // orders the read of the queue after its making
	for len(client.readerAnswers) != maxReaderAnswersQueued {
		select {
		case <-ctx.Done():
			t.Fatalf("%d answers queued behind the one the server holds; want the bound, %d", len(client.readerAnswers), maxReaderAnswersQueued)
		case <-time.After(time.Millisecond):
		}
	}
	if len(notified) != 0 {
		t.Fatal("the reader read on past a full queue of answers")
	}

	// Once the server takes them, every answer is sent, in the order read,
	// and the reader reads on.
	close(release)
	released = true
	for len(got) < sent {
		select {
		case answer := <-answers:
			got = append(got, answer["id"])
		case <-ctx.Done():
			t.Fatalf("%d of %d answers reached the server; want none dropped", len(got), sent)
		}
	}
	for i, id := range got {
		if want := fmt.Sprintf("first-%d", i); id != want {
			t.Fatalf("answers reached the server in the order %v; want the order read", got)
		}
	}
	select {
	case <-notified:
	case <-ctx.Done():
		t.Fatal("the stream's reader did not read on once the server took every answer")
	}
	close(more)
	select {
	case answer := <-answers:
		if answer["id"] != "later-0" {
			t.Fatalf("the server got the answer to %v; want the one to later-0, each answer once", answer["id"])
		}
	case <-ctx.Done():
		t.Fatal("the message after the server took every answer was never answered")
	}
	close(end)
	if err := <-callDone; err != nil {
		t.Fatalf("the call failed: %v", err)
	}
}

// The answers the readers queued before Close are owed, so Close posts them
// before it ends the session: an answer read just before the call's result
// reaches the server though the caller closes the transport at once, as it
// did when the reader posted it before it read on.
func TestStreamableHTTP_CloseSendsTheAnswersQueuedBeforeIt(t *testing.T) {
	const rounds = 100
	var got atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"x\",\"method\":5}\n\n")
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{}}\n\n", body["id"])
		case nil:
			got.Add(1)
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	for range rounds {
		client, err := NewStreamableHTTP(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := client.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(int64(1)), Method: "tools/call"}); err != nil {
			t.Fatal(err)
		}
		closeWithin(t, client, readerHeldTimeout)
	}
	if n := got.Load(); n != rounds {
		t.Errorf("the server got %d of %d answers before Close returned; want every answer queued before Close", n, rounds)
	}
}

// labelGoroutines labels the goroutines t's goroutine starts from now on,
// and those they start, with t's name, so that goroutinesIn counts t's own.
func labelGoroutines(t *testing.T) {
	pprof.SetGoroutineLabels(pprof.WithLabels(t.Context(), pprof.Labels("test", t.Name())))
}

// goroutinesIn counts t's labelled goroutines (labelGoroutines) that are in
// fn, a StreamableHTTP method, whether it was inlined or not.
func goroutinesIn(t *testing.T, fn string) int {
	var profile bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&profile, 1)
	label := fmt.Sprintf("# labels: {%q:%q}", "test", t.Name())
	frame := "(*StreamableHTTP)." + fn + "+"
	n := 0
	for group := range strings.SplitSeq(profile.String(), "\n\n") {
		if !strings.Contains(group, label) || !strings.Contains(group, frame) {
			continue
		}
		for line := range strings.SplitSeq(group, "\n") {
			if count, _, ok := strings.Cut(line, " @ "); ok {
				c, _ := strconv.Atoi(count)
				n += c
				break
			}
		}
	}
	return n
}

// closeWithin closes client, failing t if Close does not return within d.
func closeWithin(t *testing.T, client *StreamableHTTP, d time.Duration) {
	t.Helper()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = client.Close()
	}()
	select {
	case <-closed:
	case <-time.After(d):
		t.Fatalf("Close did not return within %v", d)
	}
}

// waitForGoroutines waits until want of t's goroutines are in fn.
func waitForGoroutines(t *testing.T, fn string, want int, why string) {
	t.Helper()
	deadline := time.Now().Add(readerHeldTimeout)
	for goroutinesIn(t, fn) != want {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines are in %s; want %d: %s", goroutinesIn(t, fn), fn, want, why)
		}
		time.Sleep(time.Millisecond)
	}
}

// neverTakesAnswers is a server whose tools/call stream carries messages and
// then stays open, and which never takes an answer: its POST is held until
// the client gives up on it.
func neverTakesAnswers(t *testing.T, messages []string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["method"] == "tools/call" {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, message := range messages {
				fmt.Fprintf(w, "data: %s\n\n", message)
			}
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	return server
}

// Close ends the answer sender, though the server never takes the answer it
// is sending: no sender is left behind.
func TestStreamableHTTP_CloseEndsTheAnswerSender(t *testing.T) {
	labelGoroutines(t)
	client, err := NewStreamableHTTP(neverTakesAnswers(t, []string{`{"jsonrpc":"2.0","id":"x","method":5}`}).URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	callDone := callTool(ctx, t, client)
	waitForGoroutines(t, "sendReaderAnswers", 1, "the answer was never handed to a sender")

	closeWithin(t, client, readerHeldTimeout)
	waitForGoroutines(t, "sendReaderAnswers", 0, "the sender outlived Close")
	<-callDone
}

// Close ends a reader waiting for room in a full queue of answers the server
// never takes, as it ends the sender: neither is left behind.
func TestStreamableHTTP_CloseEndsAReaderWaitingForRoom(t *testing.T) {
	labelGoroutines(t)
	messages := make([]string, maxReaderAnswersQueued+8)
	for i := range messages {
		messages[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":"srv-%d","method":5}`, i)
	}
	client, err := NewStreamableHTTP(neverTakesAnswers(t, messages).URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	callDone := callTool(ctx, t, client)
	waitForGoroutines(t, "answerBesideReader", 1, "no reader waits for room in the queue")

	closeWithin(t, client, readerHeldTimeout)
	waitForGoroutines(t, "answerBesideReader", 0, "the reader waiting for room outlived Close")
	waitForGoroutines(t, "sendReaderAnswers", 0, "the sender outlived Close")
	<-callDone
}
