package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// failedAnswerPOST is the log line of an answer whose POST failed.
const failedAnswerPOST = "failed to send response to server"

// beginResponse takes r's connection over from the server and writes an
// informational 100 Continue, so the client has the response's first byte
// and no final response. finish writes a 202 with no body, then closes the
// connection; gone is closed once the client has closed it.
func beginResponse(t *testing.T, w http.ResponseWriter) (finish func(), gone <-chan struct{}) {
	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return func() {}, make(chan struct{})
	}
	_, _ = buf.WriteString("HTTP/1.1 100 Continue\r\n\r\n")
	_ = buf.Flush()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_, _ = conn.Read(make([]byte, 1))
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			_, _ = buf.WriteString("HTTP/1.1 202 Accepted\r\nContent-Length: 0\r\n\r\n")
			_ = buf.Flush()
			_ = conn.Close()
		})
	}, closed
}

// informedOf wraps hc's transport so that informed runs with the id of an
// answer once net/http's reader has had an informational response to its
// POST: after the first response byte, which the transport saw before.
func informedOf(hc *http.Client, informed func(id string)) {
	inner := hc.Transport
	hc.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var msg struct {
			ID     any     `json:"id"`
			Method *string `json:"method"`
		}
		if req.GetBody != nil {
			if body, err := req.GetBody(); err == nil {
				_ = json.NewDecoder(body).Decode(&msg)
			}
		}
		if msg.Method == nil && msg.ID != nil {
			id := fmt.Sprint(msg.ID)
			req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
				Got1xxResponse: func(int, textproto.MIMEHeader) error { informed(id); return nil },
			}))
		}
		return inner.RoundTrip(req)
	})
}

// A cut spares an answer's POST whose response has begun, past Close's bound
// and past the bound of senders past their streams: net/http pools the
// connection of a response with no body before it hands the response over,
// so cancelled then, the POST would close a connection another request may
// hold already. It finishes, answered, and its sender ends.
func TestStreamableHTTP_ACutSparesAnAnswerWhoseResponseHasBegun(t *testing.T) {
	t.Run("past Close's bound", func(t *testing.T) {
		labelGoroutines(t)
		begun := make(chan func(), 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["method"] {
			case nil:
				finish, _ := beginResponse(t, w)
				begun <- finish
			case "tools/call":
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"m-1\",\"method\":5}\n\n")
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{}}\n\n", body["id"])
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
		if err := sendCall(t.Context(), client, 1); err != nil {
			t.Fatal(err)
		}
		var finish func()
		select {
		case finish = <-begun:
		case <-time.After(readerHeldTimeout):
			t.Fatal("the answer's POST never reached the server")
		}
		defer finish()
		closeWithin(t, client, readerHeldTimeout)
		finish()
		waitForGoroutines(t, "sendReaderAnswers", 0, "the sender of the answer whose response had begun did not end once it was answered")
		if n := countLogged(logs, failedAnswerPOST); n != 0 {
			t.Fatalf("Close's cut failed the answer's POST whose response had begun: %v", logs.logged())
		}
	})

	t.Run("past the bound of senders past their streams", func(t *testing.T) {
		labelGoroutines(t)
		const last = "99"
		var held atomic.Int32
		begun := make(chan func(), 1)
		answerBegun := make(chan struct{}) // closed once the client has seen it
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["method"] {
			case nil:
				if body["id"] == "m-"+last {
					finish, _ := beginResponse(t, w)
					begun <- finish
					return
				}
				held.Add(1)
				defer held.Add(-1)
				<-r.Context().Done()
			case "tools/call":
				id := fmt.Sprint(body["id"])
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"m-%s\",\"method\":5}\n\n", id)
				w.(http.Flusher).Flush()
				if id == last {
					select {
					case <-answerBegun:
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
		logs := &recordingHandler{}
		hc := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 2*maxLingeringSenders + 4}}
		t.Cleanup(hc.CloseIdleConnections)
		informedOf(hc, func(id string) {
			if id == "m-"+last {
				close(answerBegun)
			}
		})
		client, err := NewStreamableHTTP(server.URL, WithHTTPBasicClient(hc), WithLogger(slog.New(logs)))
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
		if err := sendCall(t.Context(), client, 99); err != nil {
			t.Fatal(err)
		}
		finish := <-begun
		defer finish()
		waitForFrames(t, "(*StreamableHTTP).handleSSEResponse.func", 0, "a stream's reader outlived its call")
		finish()
		waitForGoroutines(t, "sendReaderAnswers", maxLingeringSenders,
			"the sender of the answer whose response had begun did not end once it was answered")
		if n := countLogged(logs, failedAnswerPOST) + countLogged(logs, droppedLingering); n != 0 {
			t.Fatalf("the cut of a stream past the bound failed the answer's POST whose response had begun: %v", logs.logged())
		}
	})
}

// A cut spares at most maxLingeringSenders POSTs whose responses have begun:
// against a server that begins every answer's response and stalls, the
// senders past their streams and the POSTs spared hold no more than a bound
// each, and the streams past both drop what they owe, the POST in flight too.
func TestStreamableHTTP_AnswersWhoseResponsesBeganHoldNoMoreThanTheBounds(t *testing.T) {
	labelGoroutines(t)
	const calls, atOnce = 3 * maxLingeringSenders, 16
	var held atomic.Int32
	begun := make(map[string]chan struct{}, calls) // closed once the client has seen it
	for i := 1; i <= calls; i++ {
		begun[fmt.Sprint(i)] = make(chan struct{})
	}
	release := make(chan struct{})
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
			finish, gone := beginResponse(t, w)
			select {
			case <-release:
				finish()
			case <-gone:
			}
		case "tools/call":
			id := fmt.Sprint(body["id"])
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"m-%s\",\"method\":5}\n\n", id)
			w.(http.Flusher).Flush()
			select {
			case <-begun[id]:
			case <-r.Context().Done():
				return
			}
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{}}\n\n", id)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	logs := &recordingHandler{}
	hc := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 2*calls + 4}}
	t.Cleanup(hc.CloseIdleConnections)
	informedOf(hc, func(id string) {
		if ch, ok := begun[strings.TrimPrefix(id, "m-")]; ok {
			close(ch)
		}
	})
	client, err := NewStreamableHTTP(server.URL, WithHTTPBasicClient(hc), WithLogger(slog.New(logs)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	// A few calls at once: a burst of dials would overrun the server's
	// listen backlog.
	var wg sync.WaitGroup
	slots := make(chan struct{}, atOnce)
	for i := 1; i <= calls; i++ {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			ctx, cancel := context.WithTimeout(t.Context(), readerHeldTimeout)
			defer cancel()
			if err := sendCall(ctx, client, int64(i)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	senders := func() int { return framesIn(t, "(*StreamableHTTP).sendReaderAnswers+") }
	waitUntil(t, func() bool {
		return held.Load() == 2*maxLingeringSenders && senders() == 2*maxLingeringSenders &&
			countLogged(logs, droppedLingering) == calls-2*maxLingeringSenders
	}, func() string {
		return fmt.Sprintf("after %d streams ended, their answers' responses begun, the server holds %d POSTs, %d senders are alive and %d streams dropped what they owed; want %d, %d and %d",
			calls, held.Load(), senders(), countLogged(logs, droppedLingering), 2*maxLingeringSenders, 2*maxLingeringSenders, calls-2*maxLingeringSenders)
	})
	close(release)
	waitForGoroutines(t, "sendReaderAnswers", 0, "the senders outlived the answers the server finished")
	if n, m := len(client.lingerSlots), len(client.sparedSlots); n != 0 || m != 0 {
		t.Fatalf("%d slots for senders past their streams and %d for spared POSTs are still taken once every sender has ended", n, m)
	}
}

// A cut that comes before an answer's response has begun holds the reader of
// that response until the POST's round trip has returned: net/http's returns
// once it has closed the connection, which is then never pooled, where a
// reader let on could pool it before a round trip that sees the cut late
// does. The hold is bounded, as a RoundTripper may run the trace on the round
// trip's own goroutine.
func TestStreamableHTTP_ACutBeforeTheResponseHoldsItsReaderUntilTheRoundTripReturns(t *testing.T) {
	for _, row := range []struct {
		name string
		own  bool // the trace runs on the round trip's own goroutine
	}{
		{"the reader on a goroutine of its own", false},
		{"the reader on the round trip's goroutine", true},
	} {
		t.Run(row.name, func(t *testing.T) {
			labelGoroutines(t)
			var order, hookReturned, roundTripReturned atomic.Int64
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var msg map[string]any
				if req.Body != nil {
					_ = json.NewDecoder(req.Body).Decode(&msg)
				}
				switch {
				case req.Method == http.MethodPost && msg["method"] == "tools/call":
					stream := fmt.Sprintf("data: {\"jsonrpc\":\"2.0\",\"id\":\"m-1\",\"method\":5}\n\n"+
						"data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{}}\n\n", msg["id"])
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
						Body: io.NopCloser(strings.NewReader(stream)), Request: req}, nil
				case req.Method == http.MethodPost && msg["method"] == nil:
					<-req.Context().Done() // Close's bound cuts the POST before its response
					trace := httptrace.ContextClientTrace(req.Context())
					if row.own {
						trace.GotFirstResponseByte()
						hookReturned.Store(order.Add(1))
					} else {
						go func() {
							trace.GotFirstResponseByte()
							hookReturned.Store(order.Add(1))
						}()
						time.Sleep(50 * time.Millisecond) // the round trip sees the cut late
					}
					roundTripReturned.Store(order.Add(1))
					return nil, context.Cause(req.Context())
				default:
					return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody, Request: req}, nil
				}
			})
			client, err := NewStreamableHTTP("http://mcp.test", WithHTTPBasicClient(&http.Client{Transport: rt}))
			if err != nil {
				t.Fatal(err)
			}
			if err := sendCall(t.Context(), client, 1); err != nil {
				t.Fatal(err)
			}
			closeWithin(t, client, readerHeldTimeout)
			waitForGoroutines(t, "sendReaderAnswers", 0, "the sender of the cut answer outlived its round trip")
			waitUntil(t, func() bool { return hookReturned.Load() != 0 },
				func() string { return "the reader of the cut answer's response never went on" })
			if !row.own && hookReturned.Load() < roundTripReturned.Load() {
				t.Fatal("the reader of a response that came after its POST's cut went on before the round trip returned")
			}
		})
	}
}

// A cut takes a slot of sparedSlots only for a POST whose response has begun
// and that is still under way: one still sending is cut, one past the spared
// bound is cut too, and one that has returned leaves no slot taken.
func TestStreamableHTTP_ACutSparesOnlyAPOSTUnderWayWithItsResponseBegun(t *testing.T) {
	for _, row := range []struct {
		name        string
		state       int32
		full        bool
		cut, spared bool
	}{
		{"still sending", postSending, false, true, false},
		{"its response begun", postBegun, false, false, true},
		{"its response begun, the spared bound reached", postBegun, true, true, false},
		{"returned", postDone, false, false, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			client, err := NewStreamableHTTP("http://mcp.test")
			if err != nil {
				t.Fatal(err)
			}
			if row.full {
				for range maxLingeringSenders {
					client.sparedSlots <- struct{}{}
				}
			}
			taken := len(client.sparedSlots)
			p := new(answerPost)
			p.state.Store(row.state)
			cut := false
			client.cutPost(p, func(error) { cut = true }, errTooManyLingering)
			if spared := len(client.sparedSlots) == taken+1; cut != row.cut || spared != row.spared {
				t.Fatalf("the cut of a POST %s cut it: %v, and spared it in a slot: %v; want %v and %v", row.name, cut, spared, row.cut, row.spared)
			}
		})
	}
}
