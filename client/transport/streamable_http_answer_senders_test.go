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

// droppedLingering is the log line of the answers an ended stream still
// owes, dropped as maxLingeringSenders senders of ended streams post theirs.
const droppedLingering = "dropping the answers an ended stream still owes, unconfirmed: too many senders of ended streams"

// heldAnswerPOSTs is a server whose tools/call stream carries a message the
// reader answers itself (method not a string), then, if result says so for
// the call's id, the call's result, then stays open while open says so for
// it. It holds every answer's POST until the client gives up on it, counting
// those it holds.
func heldAnswerPOSTs(t *testing.T, held *atomic.Int32, result, open func(id string) bool) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case nil:
			held.Add(1)
			defer held.Add(-1)
			<-r.Context().Done()
		case "tools/call":
			id := fmt.Sprint(body["id"])
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"m-%s\",\"method\":5}\n\n", id)
			if result(id) {
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{}}\n\n", id)
			}
			w.(http.Flusher).Flush()
			if open(id) {
				<-r.Context().Done()
			}
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// sendCall sends a tools/call with id on client.
func sendCall(ctx context.Context, client *StreamableHTTP, id int64) error {
	_, err := client.SendRequest(ctx, JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(id), Method: "tools/call"})
	return err
}

// waitUntil waits until cond holds, failing t with why once readerHeldTimeout
// has passed.
func waitUntil(t *testing.T, cond func() bool, why func() string) {
	t.Helper()
	deadline := time.Now().Add(readerHeldTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(why())
		}
		time.Sleep(time.Millisecond)
	}
}

// A live stream's answer sender is its own: a call whose stream owes an
// answer reads its result at once, however many other live streams have a
// sender, each idle once the server took its answer.
func TestStreamableHTTP_ACallWaitsForNoOtherLiveStreamsSender(t *testing.T) {
	const live = 2 * maxLingeringSenders
	var answered atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case nil:
			answered.Add(1)
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			id := fmt.Sprint(body["id"])
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"m-%s\",\"method\":5}\n\n", id)
			w.(http.Flusher).Flush()
			if id != "0" {
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{}}\n\n", id)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewStreamableHTTP(server.URL, WithHTTPBasicClient(portSparingClient(t, 2*live+4)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	calls := make(chan error, live)
	for i := 1; i <= live; i++ {
		go func() { calls <- sendCall(t.Context(), client, int64(i)) }()
	}
	waitUntil(t, func() bool { return answered.Load() == live },
		func() string {
			return fmt.Sprintf("%d of the %d live streams' answers reached the server", answered.Load(), live)
		})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := sendCall(ctx, client, 0); err != nil {
		t.Fatalf("with %d live streams' senders idle, a call answered at once failed after %v: %v",
			live, time.Since(start).Round(time.Millisecond), err)
	}
	close(release)
	for range live {
		if err := <-calls; err != nil {
			t.Error(err)
		}
	}
}

// A call returns as soon as its stream ends, whatever the senders of ended
// streams hold: with maxLingeringSenders of them posting answers the server
// holds, the next stream's answer, dropped once its stream ends with a log
// line, holds neither its result nor its failure.
func TestStreamableHTTP_ACallIsNotHeldByTheAnswersOfEndedStreams(t *testing.T) {
	const last = "99"
	for _, row := range []struct {
		name   string
		result bool
	}{
		{"its result on the wire", true},
		{"its stream ends without one", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			var held atomic.Int32
			server := heldAnswerPOSTs(t, &held,
				func(id string) bool { return id != last || row.result },
				func(string) bool { return false })
			logs := &recordingHandler{}
			client, err := NewStreamableHTTP(server.URL, WithHTTPBasicClient(portSparingClient(t, 2*maxLingeringSenders+4)),
				WithLogger(slog.New(logs)))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			for i := 1; i <= maxLingeringSenders; i++ {
				if err := sendCall(t.Context(), client, int64(i)); err != nil {
					t.Fatal(err)
				}
			}
			waitUntil(t, func() bool { return held.Load() == maxLingeringSenders },
				func() string {
					return fmt.Sprintf("the server holds %d answers' POSTs; want %d", held.Load(), maxLingeringSenders)
				})

			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			start := time.Now()
			err = sendCall(ctx, client, 99)
			took := time.Since(start).Round(time.Millisecond)
			switch {
			case row.result && err != nil:
				t.Fatalf("the call whose result is on the wire failed after %v: %v", took, err)
			case !row.result && (err == nil || errors.Is(err, context.DeadlineExceeded)):
				t.Fatalf("the call whose stream ended without its result returned after %v with %v; want the stream's failure", took, err)
			}
			waitUntil(t, func() bool { return held.Load() <= maxLingeringSenders && countLogged(logs, droppedLingering) == 1 },
				func() string {
					return fmt.Sprintf("the server holds %d answers' POSTs and %d drop lines were logged; want at most %d, and one line: %v",
						held.Load(), countLogged(logs, droppedLingering), maxLingeringSenders, logs.logged())
				})
		})
	}
}

// Calls that give up leave no more than maxLingeringSenders senders, each
// holding one POST, however many give up, and no reader waits for a sender.
// The test's goroutines, the server's included, stay a few per POST held.
func TestStreamableHTTP_CallsThatGiveUpLeaveNoMoreSendersThanTheBound(t *testing.T) {
	labelGoroutines(t)
	const calls, perPOST = maxLingeringSenders + maxLingeringSenders/2, 6
	var held atomic.Int32
	server := heldAnswerPOSTs(t, &held, func(string) bool { return false }, func(string) bool { return true })
	logs := &recordingHandler{}
	client, err := NewStreamableHTTP(server.URL, WithHTTPBasicClient(portSparingClient(t, 2*calls+4)), WithLogger(slog.New(logs)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	// Each call gives up once its stream's sender posts its answer, not after
	// a time: one that gave up before its stream opened would leave no sender,
	// and with no more than maxLingeringSenders senders every one finds a slot.
	for i := 1; i <= calls; i++ {
		lingering := int32(min(i-1, maxLingeringSenders))
		waitUntil(t, func() bool { return held.Load() == lingering }, func() string {
			return fmt.Sprintf("before call %d the server holds %d answers' POSTs; want %d", i, held.Load(), lingering)
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = sendCall(ctx, client, int64(i))
		}()
		waitUntil(t, func() bool { return held.Load() == lingering+1 }, func() string {
			return fmt.Sprintf("call %d's answer POST is not held: the server holds %d; want %d", i, held.Load(), lingering+1)
		})
		cancel()
		<-done
	}
	senders := func() int { return framesIn(t, "(*StreamableHTTP).sendReaderAnswers+") }
	waiting := func() int { return framesIn(t, "(*StreamableHTTP).answerBesideReader+") }
	waitUntil(t, func() bool {
		return held.Load() <= maxLingeringSenders && senders() <= maxLingeringSenders && waiting() == 0 &&
			framesIn(t, "") <= perPOST*maxLingeringSenders
	}, func() string {
		return fmt.Sprintf("after %d calls that gave up the server holds %d answers' POSTs; %d senders, %d readers waiting for one and %d goroutines in all are alive; want at most %d, %d, none and %d",
			calls, held.Load(), senders(), waiting(), framesIn(t, ""), maxLingeringSenders, maxLingeringSenders, perPOST*maxLingeringSenders)
	})
	if n := countLogged(logs, droppedLingering); n == 0 {
		t.Errorf("no ended stream's answer was logged as dropped: %v", logs.logged())
	}
}

// Calls that give up while their streams' readers wait for room leave no
// more than maxLingeringSenders senders: a reader stops waiting once its
// stream's context ends, and the stream ends, its sender lingering or cut.
// Each stream owes more answers than its queue and its sender's POST hold,
// and the server holds every answer's POST. The test's goroutines, the
// server's included, stay a few per POST held.
func TestStreamableHTTP_CallsThatGiveUpOnAFullQueueLeaveNoMoreSendersThanTheBound(t *testing.T) {
	labelGoroutines(t)
	const calls, owed, perPOST = maxLingeringSenders + maxLingeringSenders/2, maxReaderAnswersQueued + 4, 6
	var held atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case nil:
			held.Add(1)
			defer held.Add(-1)
			<-r.Context().Done()
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			for i := range owed {
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"m-%v-%d\",\"method\":5}\n\n", body["id"], i)
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	logs := &recordingHandler{}
	client, err := NewStreamableHTTP(server.URL, WithHTTPBasicClient(portSparingClient(t, 2*calls+4)), WithLogger(slog.New(logs)))
	if err != nil {
		t.Fatal(err)
	}
	client.answerTimeout = 2 * time.Second
	t.Cleanup(func() { _ = client.Close() })
	senders := func() int { return framesIn(t, "(*StreamableHTTP).sendReaderAnswers+") }
	waiting := func() int { return framesIn(t, "(*StreamableHTTP).queueAnswer+") }
	// The calls give up once every reader waits for room, not after a time: a
	// slow machine opens fewer streams in a given time, and with no more than
	// maxLingeringSenders ended streams every sender finds a slot.
	giveUp, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	for i := 1; i <= calls; i++ {
		wg.Go(func() { _ = sendCall(giveUp, client, int64(i)) })
	}
	waitUntil(t, func() bool { return waiting() == calls }, func() string {
		return fmt.Sprintf("%d of %d readers wait for room in their queues", waiting(), calls)
	})
	cancel()
	wg.Wait()
	waitUntil(t, func() bool {
		return held.Load() <= maxLingeringSenders && senders() <= maxLingeringSenders && waiting() == 0 &&
			framesIn(t, "") <= perPOST*maxLingeringSenders
	}, func() string {
		return fmt.Sprintf("after %d calls that gave up on full queues the server holds %d answers' POSTs; %d senders, %d readers waiting for room and %d goroutines in all are alive; want at most %d, %d, none and %d",
			calls, held.Load(), senders(), waiting(), framesIn(t, ""), maxLingeringSenders, maxLingeringSenders, perPOST*maxLingeringSenders)
	})
	if n := countLogged(logs, droppedLingering); n == 0 {
		t.Errorf("no ended stream's answer was logged as dropped: %v", logs.logged())
	}
	if n := countLogged(logs, droppedAtStreamEnd); n < calls {
		t.Errorf("%d answers the readers waited to queue were logged as dropped; want at least %d, one per stream", n, calls)
	}
	if n := countLogged(logs, "panic"); n != 0 {
		t.Errorf("%d panics were logged: %v", n, logs.logged())
	}
}

// droppedAtStreamEnd is the log line of an answer a reader waited to queue
// until its stream's context ended.
const droppedAtStreamEnd = "dropping an answer not queued before its stream ended"

// countLogged counts the messages logs kept that hold line.
func countLogged(logs *recordingHandler, line string) int {
	n := 0
	for _, m := range logs.logged() {
		if strings.Contains(m, line) {
			n++
		}
	}
	return n
}
