package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// readerHeldTimeout bounds the wait for a stream to read on; it is only
// reached when the stream's reader is held.
const readerHeldTimeout = 5 * time.Second

// portSparingClient is the HTTP client of a test that holds up to conns
// connections to one host at once. It keeps them idle for reuse, where the
// default transport keeps two and closes the rest into TIME_WAIT, and its
// dials wait out a host with no ephemeral port free (dialSparingPorts), so a
// refused dial is not taken for a hole the transport left. Its idle
// connections are closed when t ends.
func portSparingClient(t *testing.T, conns int) *http.Client {
	hc := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: conns, DialContext: dialSparingPorts}}
	t.Cleanup(hc.CloseIdleConnections)
	return hc
}

// dialSparingPorts dials, and retries a dial the host refuses for want of an
// ephemeral port (EADDRNOTAVAIL; WSAEADDRNOTAVAIL on Windows) every 20 ms,
// for readerHeldTimeout at most.
func dialSparingPorts(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	deadline := time.Now().Add(readerHeldTimeout)
	for {
		conn, err := d.DialContext(ctx, network, addr)
		exhausted := errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.Errno(10049))
		if !exhausted || time.Now().After(deadline) {
			return conn, err
		}
		select {
		case <-time.After(20 * time.Millisecond):
		case <-ctx.Done():
			return nil, err
		}
	}
}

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

// The answers a stream's reader owes are sent one at a time, in the order
// read, and only maxReaderAnswersQueued wait behind the one being sent: past
// them the reader waits for room. No answer is dropped, and only a server
// that leaves its answers untaken slows its stream.
func TestStreamableHTTP_TheAnswersReadersOweGoInOrderAndAreBounded(t *testing.T) {
	// The first answer is held, the bound's worth fit behind it, and the
	// reader reads on to the notification after them; the one after that
	// finds the queue full.
	const first = 1 + maxReaderAnswersQueued
	invalid := func(name string, n int) []string {
		lines := make([]string, n)
		for i := range lines {
			lines[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":"%s-%d","method":5}`, name, i)
		}
		return lines
	}
	more, end, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	answers := make(chan map[string]any, 2*first)
	server := heldAnswersServer(t, invalid("first", first), invalid("later", 1), more, end, release, answers)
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

	// The server holds the first answer, and the bound's worth queue behind
	// it: the reader reads on past them.
	var got []any
	select {
	case answer := <-answers:
		got = append(got, answer["id"])
	case <-ctx.Done():
		t.Fatal("no answer reached the server")
	}
	select {
	case <-notified:
	case <-ctx.Done():
		t.Fatalf("the reader stopped before %d answers were queued behind the one the server holds; want the bound, %d", maxReaderAnswersQueued, maxReaderAnswersQueued)
	}
	// One more finds the queue full, and the reader waits for room.
	close(more)
	select {
	case <-notified:
		t.Fatalf("the reader read on past a full queue of %d answers", maxReaderAnswersQueued)
	case <-time.After(100 * time.Millisecond):
	}

	// Once the server takes them, every answer is sent, in the order read,
	// and the reader reads on.
	close(release)
	released = true
	for len(got) < first+1 {
		select {
		case answer := <-answers:
			got = append(got, answer["id"])
		case <-ctx.Done():
			t.Fatalf("%d of %d answers reached the server; want none dropped", len(got), first+1)
		}
	}
	for i, id := range got {
		want := fmt.Sprintf("first-%d", i)
		if i == first {
			want = "later-0"
		}
		if id != want {
			t.Fatalf("answers reached the server in the order %v; want the order read, each once", got)
		}
	}
	select {
	case <-notified:
	case <-ctx.Done():
		t.Fatal("the stream's reader did not read on once the server took every answer")
	}
	close(end)
	if err := <-callDone; err != nil {
		t.Fatalf("the call failed: %v", err)
	}
}

// The answers the readers queued before Close are owed, so Close posts them
// before it ends the session: an answer read just before the call's result
// reaches the server though the caller closes the transport at once.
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
	hc := portSparingClient(t, 8)
	for range rounds {
		client, err := NewStreamableHTTP(server.URL, WithHTTPBasicClient(hc))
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

// framesIn counts t's labelled goroutines (labelGoroutines) whose stack
// holds frame, a function's name with the "+" its offset follows, whether it
// was inlined or not.
func framesIn(t *testing.T, frame string) int {
	var profile bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&profile, 1)
	label := fmt.Sprintf("# labels: {%q:%q}", "test", t.Name())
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

// waitForGoroutines waits until want of t's goroutines are in fn, a
// StreamableHTTP method.
func waitForGoroutines(t *testing.T, fn string, want int, why string) {
	t.Helper()
	waitForFrames(t, "(*StreamableHTTP)."+fn+"+", want, why)
}

// waitForFrames waits until want of t's goroutines are in frame (framesIn).
func waitForFrames(t *testing.T, frame string, want int, why string) {
	t.Helper()
	deadline := time.Now().Add(readerHeldTimeout)
	for framesIn(t, frame) != want {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines are in %s; want %d: %s", framesIn(t, frame), strings.TrimSuffix(frame, "+"), want, why)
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
	if err := <-callDone; !errors.Is(err, ErrTransportClosed) {
		t.Fatalf("the call Close cut returned %v; want ErrTransportClosed", err)
	}
}

// Close ends a reader waiting for room in a full queue of answers the server
// never takes, as it ends the sender: neither is left behind, and the answer
// the reader could not queue is dropped with a log line.
func TestStreamableHTTP_CloseEndsAReaderWaitingForRoom(t *testing.T) {
	labelGoroutines(t)
	messages := make([]string, maxReaderAnswersQueued+8)
	for i := range messages {
		messages[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":"srv-%d","method":5}`, i)
	}
	logs := &recordingHandler{}
	client, err := NewStreamableHTTP(neverTakesAnswers(t, messages).URL, WithLogger(slog.New(logs)))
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
	if err := <-callDone; !errors.Is(err, ErrTransportClosed) {
		t.Fatalf("the call Close cut returned %v; want ErrTransportClosed", err)
	}
	if !slices.ContainsFunc(logs.logged(), func(m string) bool { return strings.Contains(m, droppedAtClose) }) {
		t.Errorf("no answer was logged as dropped at Close; logged %v", logs.logged())
	}
}

// droppedAtClose is the log line of an answer a reader could not queue
// before Close began.
const droppedAtClose = "dropping an answer not queued before Close"

// Once Close has begun a reader queues nothing more, though its stream's
// sender is alive and the queue has room: each answer it hands over then is
// dropped with a log line, and only those queued before reach the server.
func TestStreamableHTTP_NothingIsQueuedOnceCloseHasBegun(t *testing.T) {
	const later = 16
	got := make(chan string, 2*later)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if id := fmt.Sprint(body["id"]); r.Method == http.MethodPost && body["method"] == nil {
			got <- id
			if id == "first" {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	logs := &recordingHandler{}
	client, err := NewStreamableHTTP(server.URL, WithLogger(slog.New(logs)))
	if err != nil {
		t.Fatal(err)
	}
	answer := func(id string) *JSONRPCResponse {
		return NewJSONRPCResultResponse(mcp.NewRequestId(id), json.RawMessage(`{}`))
	}
	var stream serverStream
	client.answerBesideReader(&stream, answer("first"))
	select {
	case <-got: // the sender posts it, and the server holds it
	case <-time.After(readerHeldTimeout):
		t.Fatal("the first answer never reached the server")
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = client.Close()
	}()
	<-client.closed
	for i := range later {
		client.answerBesideReader(&stream, answer(fmt.Sprintf("later-%d", i)))
	}
	close(release)
	stream.endStream()
	select {
	case <-closed:
	case <-time.After(readerHeldTimeout):
		t.Fatal("Close did not return")
	}
	close(got)
	for id := range got {
		if id != "first" {
			t.Errorf("the server got the answer %s, handed over once Close had begun", id)
		}
	}
	dropped := 0
	for _, m := range logs.logged() {
		if strings.Contains(m, droppedAtClose) {
			dropped++
		}
	}
	if dropped != later {
		t.Errorf("%d answers were logged as dropped at Close; want the %d handed over once it had begun", dropped, later)
	}
}

// What Close posts of a stream's answers is a prefix of what its reader
// read, in order: once Close has begun nothing more is queued, so an answer
// the reader could not queue in time is dropped with every one after it.
// Many streams owe answers, the server takes each within a few milliseconds,
// and Close lands at a random instant.
func TestStreamableHTTP_WhatCloseSendsIsAPrefixOfWhatWasRead(t *testing.T) {
	const rounds, calls, pings = 20, 24, 12
	for round := range rounds {
		var mu sync.Mutex
		got := map[string][]int{} // a call's id: the pings answered, in arrival order
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["method"] {
			case "tools/call":
				w.Header().Set("Content-Type", "text/event-stream")
				for i := range pings {
					fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"%v/%d\",\"method\":\"ping\"}\n\n", body["id"], i)
					w.(http.Flusher).Flush()
					if i%4 == 0 {
						time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond)
					}
				}
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{}}\n\n", body["id"])
			case nil:
				time.Sleep(time.Duration(rand.IntN(4)) * time.Millisecond)
				id, _ := body["id"].(string)
				call, ping, _ := strings.Cut(id, "/")
				n, _ := strconv.Atoi(ping)
				mu.Lock()
				got[call] = append(got[call], n)
				mu.Unlock()
				w.WriteHeader(http.StatusAccepted)
			default:
				w.WriteHeader(http.StatusAccepted)
			}
		}))
		hc := portSparingClient(t, 2*calls+4)
		client, err := NewStreamableHTTP(server.URL, WithHTTPBasicClient(hc))
		if err != nil {
			t.Fatal(err)
		}
		if err := client.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for i := range calls {
			wg.Go(func() {
				_, _ = client.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(int64(i + 1)), Method: "tools/call"})
			})
		}
		time.Sleep(time.Duration(rand.IntN(60)) * time.Millisecond)
		closeWithin(t, client, readerHeldTimeout)
		wg.Wait()
		server.Close()
		hc.CloseIdleConnections()
		for call, seq := range got {
			for i, n := range seq {
				if n != i {
					t.Fatalf("round %d, call %s: the server got the answers to pings %v; want a prefix of the %d read, in order", round, call, seq, pings)
				}
			}
		}
	}
}

// The answers a stream's reader owes wait for none of another stream's: a
// server that leaves one stream's answers untaken, more of them than the
// queue holds, holds that stream alone, and another stream's answer and
// result go through meanwhile.
func TestStreamableHTTP_AStreamsAnswersWaitForNoOtherStreams(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	otherAnswered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case nil:
			id, _ := body["id"].(string)
			if id == "other-0" {
				close(otherAnswered)
			}
			if strings.HasPrefix(id, "held-") {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fmt.Sprint(body["id"]) == "1" {
				for i := range maxReaderAnswersQueued + 2 {
					fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"held-%d\",\"method\":5}\n\n", i)
				}
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"other-0\",\"method\":5}\n\n")
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{\"content\":[]}}\n\n", body["id"])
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
	labelGoroutines(t)
	ctx, cancel := context.WithTimeout(t.Context(), readerHeldTimeout)
	defer cancel()
	held := callTool(ctx, t, client)
	// The held stream's answers fill its queue, and its reader waits for room.
	waitForGoroutines(t, "answerBesideReader", 1, "the held stream's reader never waited for room")

	other := make(chan error, 1)
	go func() {
		_, err := client.SendRequest(ctx, JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(int64(2)), Method: "tools/call", Params: map[string]any{"name": "x"}})
		other <- err
	}()
	select {
	case <-otherAnswered:
	case <-ctx.Done():
		t.Fatal("the other stream's answer waited behind the held stream's")
	}
	select {
	case err := <-other:
		if err != nil {
			t.Fatalf("the other call failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the other call waited behind the held stream's answers")
	}
	cancel()
	if err := <-held; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled held call returned %v; want context.Canceled", err)
	}
}

// A stream's answer sender ends once its stream has ended and its answers
// are posted, with the transport still open: a transport that serves many
// streams keeps no sender of one long gone.
func TestStreamableHTTP_AStreamsAnswerSenderEndsWithIt(t *testing.T) {
	labelGoroutines(t)
	answered, release := make(chan struct{}, 1), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case nil:
			answered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"x\",\"method\":5}\n\n")
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{}}\n\n", body["id"])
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
	if err := <-callTool(t.Context(), t, client); err != nil {
		t.Fatal(err)
	}
	select {
	case <-answered:
	case <-time.After(readerHeldTimeout):
		t.Fatal("the stream's answer never reached the server")
	}
	// The sender is seen posting the answer the server holds, then gone once
	// the server takes it.
	waitForGoroutines(t, "sendReaderAnswers", 1, "the stream's answer sender was never seen")
	close(release)
	waitForGoroutines(t, "sendReaderAnswers", 0, "the sender of a stream that has ended outlived it")
}

// Once Close's wait for the answers queued has ended, a sender posts none
// of those still queued: it drops them with one log line, and no POST
// follows the one Close cut short.
func TestStreamableHTTP_PastClosesWaitTheAnswersQueuedAreDropped(t *testing.T) {
	labelGoroutines(t)
	const queued = 3
	messages := make([]string, queued)
	for i := range messages {
		messages[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":"srv-%d","method":5}`, i)
	}
	// The server holds the first answer and never takes it; the others queue
	// behind it, and the notification after them says they have.
	more, end, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	posted := make(chan map[string]any, queued)
	server := heldAnswersServer(t, messages, nil, more, end, release, posted)
	logs := &recordingHandler{}
	client, err := NewStreamableHTTP(server.URL, WithLogger(slog.New(logs)))
	if err != nil {
		t.Fatal(err)
	}
	notified := make(chan struct{}, 2)
	client.SetNotificationHandler(func(mcp.JSONRPCNotification) { notified <- struct{}{} })
	ctx, cancel := context.WithTimeout(t.Context(), readerHeldTimeout)
	defer cancel()
	callDone := callTool(ctx, t, client)
	select {
	case <-posted:
	case <-ctx.Done():
		t.Fatal("no answer reached the server")
	}
	select {
	case <-notified:
	case <-ctx.Done():
		t.Fatal("the reader never read past the answers it owes")
	}

	closeWithin(t, client, readerHeldTimeout)
	waitForGoroutines(t, "sendReaderAnswers", 0, "the sender outlived Close")
	// Close ends the call, unless the call's deadline came before Close began.
	if err := <-callDone; !errors.Is(err, ErrTransportClosed) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the call Close cut returned %v; want ErrTransportClosed, or DeadlineExceeded", err)
	}
	var failed, dropped int
	for _, m := range logs.logged() {
		switch {
		case strings.Contains(m, "failed to send response to server"):
			failed++
		case strings.Contains(m, "Close's wait has ended, dropping the answers still queued"):
			dropped++
		}
	}
	if failed != 1 || dropped != 1 {
		t.Fatalf("%d answers' POSTs failed and %d drop lines were logged; want the one POST Close cut short, then one line for the %d still queued: %v",
			failed, dropped, queued-1, logs.logged())
	}
}

// Once Close waits for the senders, none starts (awaitReaderAnswers): an
// Add that lifted the WaitGroup from zero during the Wait would be a misuse,
// and a sender started then would go unawaited.
func TestStreamableHTTP_NoAnswerSenderStartsOnceCloseWaits(t *testing.T) {
	labelGoroutines(t)
	client, err := NewStreamableHTTP("http://127.0.0.1:1/mcp")
	if err != nil {
		t.Fatal(err)
	}
	closeWithin(t, client, readerHeldTimeout)
	if client.startAnswerSender(client.newAnswerSender(), "") {
		t.Fatal("an answer sender started after Close had waited for the senders")
	}
}

// A server that ends its streams with answers still owed, and takes none,
// costs the transport no more than maxLingeringSenders senders past their
// streams, each holding one POST, however often a stream ends: the listener
// never waits for a sender, and a stream that ends with the bound reached
// drops what it still owes with a log line. Once the server takes the
// answers, the senders end.
func TestStreamableHTTP_TheAnswerSendersAreBounded(t *testing.T) {
	labelGoroutines(t)
	var gets, held atomic.Int32
	var quiet atomic.Bool
	take := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodDelete:
			return
		case http.MethodGet:
			n := gets.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if quiet.Load() {
				w.(http.Flusher).Flush()
				<-r.Context().Done() // a stream that owes nothing
				return
			}
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"p-%d\",\"method\":\"ping\"}\n\n", n)
			return // the stream ends with its ping's answer owed
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case nil:
			held.Add(1)
			defer held.Add(-1)
			select {
			case <-take:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusAccepted)
		case string(mcp.MethodInitialize):
			w.Header().Set(HeaderKeySessionID, "s1")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"protocolVersion":%q,"capabilities":{},"serverInfo":{"name":"s","version":"1"}}}`,
				body["id"], mcp.ProtocolVersion20251125)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	logs := &recordingHandler{}
	client, err := NewStreamableHTTP(server.URL, WithHTTPBasicClient(portSparingClient(t, maxLingeringSenders+8)),
		WithContinuousListening(), WithLogger(slog.New(logs)))
	if err != nil {
		t.Fatal(err)
	}
	client.retryInterval = 5 * time.Millisecond
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	initializeOn(t, client)

	waitUntil(t, func() bool { return countLogged(logs, droppedLingering) >= 8 }, func() string {
		return fmt.Sprintf("after %d streams %d ended streams' answers were dropped, and %d answers are held; want the listener to read on past the bound",
			gets.Load(), countLogged(logs, droppedLingering), held.Load())
	})
	quiet.Store(true)
	waitUntil(t, func() bool {
		return held.Load() == maxLingeringSenders && framesIn(t, "(*StreamableHTTP).sendReaderAnswers+") == maxLingeringSenders
	}, func() string {
		return fmt.Sprintf("once no stream owes more the server holds %d answers' POSTs and %d senders are alive; want %d of each",
			held.Load(), framesIn(t, "(*StreamableHTTP).sendReaderAnswers+"), maxLingeringSenders)
	})

	close(take)
	waitForGoroutines(t, "sendReaderAnswers", 0, "the senders outlived the answers they owed")
	if n := len(client.lingerSlots); n != 0 {
		t.Fatalf("%d slots for senders past their streams are still taken once every sender has ended", n)
	}
}
