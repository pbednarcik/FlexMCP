package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// Close waits for no answer sender with nothing queued: whether the stream's
// reader is idle, blocked in the caller's notification handler, or calls
// Close from that handler, Close returns at once.
func TestStreamableHTTP_CloseWaitsForNoSenderWithNothingQueued(t *testing.T) {
	for _, row := range []string{"reader idle", "handler blocked", "Close from the handler"} {
		t.Run(row, func(t *testing.T) {
			answered := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				switch body["method"] {
				case nil:
					select {
					case answered <- struct{}{}:
					default:
					}
					w.WriteHeader(http.StatusAccepted)
				case "tools/call":
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"m\",\"method\":5}\n\n")
					w.(http.Flusher).Flush()
					select {
					case <-answered:
					case <-r.Context().Done():
						return
					}
					fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\n\n")
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				default:
					w.WriteHeader(http.StatusAccepted)
				}
			}))
			t.Cleanup(server.Close)
			client, err := NewStreamableHTTP(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			inHandler, unblock := make(chan struct{}), make(chan struct{})
			closedIn := make(chan time.Duration, 1)
			client.SetNotificationHandler(func(mcp.JSONRPCNotification) {
				close(inHandler)
				switch row {
				case "handler blocked":
					<-unblock
				case "Close from the handler":
					start := time.Now()
					_ = client.Close()
					closedIn <- time.Since(start)
				}
			})
			call := callTool(t.Context(), t, client)
			select {
			case <-inHandler: // the answer was taken, and the sender idles
			case <-time.After(readerHeldTimeout):
				t.Fatal("the notification after the answer never reached the handler")
			}
			var took time.Duration
			if row == "Close from the handler" {
				took = <-closedIn
			} else {
				start := time.Now()
				closeWithin(t, client, readerHeldTimeout)
				took = time.Since(start)
			}
			close(unblock)
			if err := <-call; !errors.Is(err, ErrTransportClosed) {
				t.Fatalf("the call Close cut returned %v; want ErrTransportClosed", err)
			}
			if took > closeAnswersTimeout/2 {
				t.Fatalf("Close took %v with no answer queued; want it at once", took.Round(time.Millisecond))
			}
		})
	}
}

// fullQueueServer answers a tools/call with a stream of 30 messages the
// reader answers itself, more than a sender queues, then holds the stream; it
// holds every answer's POST until take is closed, counting those it got.
func fullQueueServer(t *testing.T, posts *atomic.Int32, take <-chan struct{}) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case nil:
			posts.Add(1)
			select {
			case <-take:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			for i := range 30 {
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"m-%v-%d\",\"method\":5}\n\n", body["id"], i)
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// Readers that wait for room in a full queue while Close begins leave it,
// and Close returns within its bound, whatever the server holds.
func TestStreamableHTTP_CloseEndsReadersWaitingForRoomWithinItsBound(t *testing.T) {
	for _, streams := range []int{1, 6} {
		t.Run(fmt.Sprintf("streams=%d", streams), func(t *testing.T) {
			labelGoroutines(t)
			var posts atomic.Int32
			take := make(chan struct{})
			t.Cleanup(func() { close(take) })
			client, err := NewStreamableHTTP(fullQueueServer(t, &posts, take).URL)
			if err != nil {
				t.Fatal(err)
			}
			var calls sync.WaitGroup
			for i := 1; i <= streams; i++ {
				calls.Go(func() { _ = sendCall(t.Context(), client, int64(i)) })
			}
			waitUntil(t, func() bool { return framesIn(t, "(*StreamableHTTP).answerBesideReader+") == streams },
				func() string {
					return fmt.Sprintf("%d of %d readers wait for room", framesIn(t, "(*StreamableHTTP).answerBesideReader+"), streams)
				})
			start := time.Now()
			closeWithin(t, client, 2*closeAnswersTimeout)
			if took := time.Since(start); took > closeAnswersTimeout+closeAnswersTimeout/2 {
				t.Fatalf("Close took %v; want its bound, %v", took.Round(time.Millisecond), closeAnswersTimeout)
			}
			calls.Wait()
		})
	}
}

// closingLogger calls onDrop when the transport logs an answer it could not
// queue before Close.
type closingLogger struct{ onDrop func() }

func (h *closingLogger) Enabled(context.Context, slog.Level) bool { return true }

func (h *closingLogger) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, droppedAtClose) {
		h.onDrop()
	}
	return nil
}

func (h *closingLogger) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *closingLogger) WithGroup(string) slog.Handler      { return h }

// A drop is logged outside the lock readers queue under: a logger that calls
// Close from the drop line returns, and so does the Close it raced.
func TestStreamableHTTP_ALoggerThatClosesFromADropLineReturns(t *testing.T) {
	var posts atomic.Int32
	take := make(chan struct{})
	t.Cleanup(func() { close(take) })
	server := fullQueueServer(t, &posts, take)
	var client *StreamableHTTP
	var once sync.Once
	logger := &closingLogger{onDrop: func() { once.Do(func() { _ = client.Close() }) }}
	client, err := NewStreamableHTTP(server.URL, WithLogger(slog.New(logger)))
	if err != nil {
		t.Fatal(err)
	}
	labelGoroutines(t)
	call := callTool(t.Context(), t, client)
	waitUntil(t, func() bool { return framesIn(t, "(*StreamableHTTP).answerBesideReader+") == 1 },
		func() string { return "the reader never waited for room" })
	closeWithin(t, client, 2*closeAnswersTimeout)
	if err := <-call; !errors.Is(err, ErrTransportClosed) {
		t.Fatalf("the call Close cut returned %v; want ErrTransportClosed", err)
	}
}

// A reader that checked Close before it began, and queues after, is waited
// for: Close's barrier holds the senders until no reader is between its check
// and its send, so the answer it queues is posted, not left in the queue.
func TestStreamableHTTP_CloseWaitsForAReaderBetweenItsCheckAndItsSend(t *testing.T) {
	got := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Method == http.MethodPost && body["method"] == nil {
			got <- fmt.Sprint(body["id"])
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	client, err := NewStreamableHTTP(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	answer := func(id string) *JSONRPCResponse {
		return NewJSONRPCResultResponse(mcp.NewRequestId(id), json.RawMessage(`{}`))
	}
	var stream serverStream
	client.answerBesideReader(&stream, answer("first"))
	select {
	case <-got:
	case <-time.After(readerHeldTimeout):
		t.Fatal("the first answer never reached the server")
	}

	// The test is the reader, past its check of closed and not yet queued.
	client.queueMu.RLock()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = client.Close()
	}()
	<-client.closed
	time.Sleep(50 * time.Millisecond) // a sender that left at closed has by now
	stream.sender.owed.Add(1)
	stream.sender.answers <- answer("second")
	client.queueMu.RUnlock()
	select {
	case <-closed:
	case <-time.After(readerHeldTimeout):
		t.Fatal("Close did not return")
	}
	stream.endStream()
	select {
	case id := <-got:
		if id != "second" {
			t.Fatalf("the server got %s; want second", id)
		}
	default:
		t.Fatal("the answer queued by a reader Close waited for never reached the server")
	}
}
