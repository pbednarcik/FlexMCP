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
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// frameOf is fn's frame as framesIn matches it, named from the function
// value, so that a rename of fn renames it too. fn is a function or a method
// expression: a method value's name never matches a frame.
func frameOf(fn any) string {
	return runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name() + "+"
}

// unheldUntil waits until done holds, failing t once one of t's goroutines
// is held in holdCutReader meanwhile: no cut was made, so no reader of a
// response may wait for its POST.
func unheldUntil(t *testing.T, done func() bool, why string) {
	t.Helper()
	deadline := time.Now().Add(readerHeldTimeout)
	for !done() {
		if n := framesIn(t, frameOf(holdCutReader)); n != 0 {
			t.Fatalf("%s: %d of net/http's readers were held for a cut no one made", why, n)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not done within %v", why, readerHeldTimeout)
		}
		time.Sleep(time.Millisecond)
	}
}

// pingThenResult answers a tools/call with a stream that carries a ping,
// which the stream's reader answers, then the call's result.
func pingThenResult(w http.ResponseWriter, id any) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"p-1\",\"method\":\"ping\"}\n\n")
	fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{}}\n\n", id)
}

// Only a cut holds net/http's reader of an answer's response: a POST the
// server redirects reads a second response, and a header function or an
// OAuth refresh that makes requests of its own with the POST's context reads
// theirs, and none of them waits for the POST, which on HTTP/2 would hold
// every call on the connection. A redirect's second hop finds the response
// begun and leaves it so.
func TestStreamableHTTP_OnlyACutHoldsTheReaderOfAnAnswersResponse(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		name := "a redirected answer, HTTP/1"
		if h2 {
			name = "a redirected answer, HTTP/2, with a call on its connection"
		}
		t.Run(name, func(t *testing.T) {
			labelGoroutines(t)
			var taken atomic.Int32
			wrote := make(chan struct{}, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				switch {
				case body["method"] == "tools/call":
					pingThenResult(w, body["id"])
				case body["method"] == "ping":
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{}}`, body["id"])
				case body["method"] == nil && r.URL.RawQuery == "":
					http.Redirect(w, r, r.URL.Path+"?hop=2", http.StatusTemporaryRedirect)
				case body["method"] == nil:
					w.WriteHeader(http.StatusAccepted)
					w.(http.Flusher).Flush()
					taken.Add(1)
					wrote <- struct{}{}
				default:
					w.WriteHeader(http.StatusAccepted)
				}
			}))
			var opts []StreamableHTTPCOption
			if h2 {
				server.EnableHTTP2 = true
				server.StartTLS()
				opts = append(opts, WithHTTPBasicClient(server.Client()))
			} else {
				server.Start()
			}
			t.Cleanup(server.Close)
			client, err := NewStreamableHTTP(server.URL+"/mcp", opts...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			if err := sendCall(t.Context(), client, 1); err != nil {
				t.Fatal(err)
			}
			pinged := make(chan error, 1)
			go func() {
				select {
				case <-wrote:
				case <-t.Context().Done():
					return
				}
				if !h2 {
					pinged <- nil
					return
				}
				// A call of the caller's on the connection the answer's
				// second response came on.
				_, err := client.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(2)), Method: "ping"})
				pinged <- err
			}()
			var pingErr error
			unheldUntil(t, func() bool {
				select {
				case pingErr = <-pinged:
					pinged <- pingErr
				default:
					return false
				}
				return taken.Load() == 1 && framesIn(t, frameOf((*StreamableHTTP).sendReaderAnswers)) == 0
			}, "the answer's POST, redirected once")
			if pingErr != nil {
				t.Fatalf("the caller's ping failed: %v", pingErr)
			}
		})
	}

	t.Run("a header function's request", func(t *testing.T) {
		labelGoroutines(t)
		var taken atomic.Int32
		other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		t.Cleanup(other.Close)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["method"] {
			case "tools/call":
				pingThenResult(w, body["id"])
			case nil:
				taken.Add(1)
				w.WriteHeader(http.StatusAccepted)
			default:
				w.WriteHeader(http.StatusAccepted)
			}
		}))
		t.Cleanup(server.Close)
		fetch := &http.Client{Transport: &http.Transport{}}
		t.Cleanup(fetch.CloseIdleConnections)
		client, err := NewStreamableHTTP(server.URL, WithHTTPHeaderFunc(func(ctx context.Context) map[string]string {
			// A token fetched with the request's context.
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, other.URL, nil)
			if resp, err := fetch.Do(req); err == nil {
				_ = resp.Body.Close()
			}
			return nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		if err := sendCall(t.Context(), client, 1); err != nil {
			t.Fatal(err)
		}
		unheldUntil(t, func() bool {
			return taken.Load() == 1 && framesIn(t, frameOf((*StreamableHTTP).sendReaderAnswers)) == 0
		}, "the answer's POST, its header function fetching with its context")
	})

	t.Run("an OAuth refresh", func(t *testing.T) {
		labelGoroutines(t)
		as := newRefreshServer(t, singleUseTokens(0))
		store := NewMemoryTokenStore()
		var base string
		token := func(access string, expires time.Time) *Token {
			return &Token{AccessToken: access, TokenType: "Bearer", RefreshToken: "single-use", Resource: base, Issuer: as.URL, ExpiresAt: expires}
		}
		var refreshed atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["method"] {
			case "tools/call":
				// The token expires before the answer's POST reads it.
				_ = store.SaveToken(t.Context(), token("old-access", time.Now().Add(-time.Minute)))
				pingThenResult(w, body["id"])
			case nil:
				if r.Header.Get("Authorization") == "Bearer new-access" {
					refreshed.Add(1)
				}
				w.WriteHeader(http.StatusAccepted)
			default:
				w.WriteHeader(http.StatusAccepted)
			}
		}))
		t.Cleanup(server.Close)
		base = server.URL + "/mcp"
		if err := store.SaveToken(t.Context(), token("old-access", time.Now().Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
		client, err := NewStreamableHTTP(base, WithLogger(slog.New(&recordingHandler{})), WithHTTPOAuth(OAuthConfig{
			ClientID: "client", TokenStore: store, AuthServerMetadataURL: as.URL + "/.well-known/oauth-authorization-server",
		}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		if err := sendCall(t.Context(), client, 1); err != nil {
			t.Fatal(err)
		}
		unheldUntil(t, func() bool {
			return refreshed.Load() == 1 && framesIn(t, frameOf((*StreamableHTTP).sendReaderAnswers)) == 0
		}, "the answer's POST, its token refreshed")
		if n := as.refreshes.Load(); n != 1 {
			t.Fatalf("the token endpoint got %d refresh requests; want 1", n)
		}
	})
}

// A cut spares an answer's POST only once its own response has begun: a
// request a header function makes with the POST's context, before the POST
// goes out, begins nothing of it, so Close's cut still cuts a POST the server
// holds unanswered, and no slot of sparedSlots stays taken.
func TestStreamableHTTP_AHeaderFunctionsRequestDoesNotSpareAnAnswerFromACut(t *testing.T) {
	labelGoroutines(t)
	var held atomic.Int32
	release := make(chan struct{})
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(other.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case "tools/call":
			pingThenResult(w, body["id"])
		case nil:
			held.Add(1)
			defer held.Add(-1)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) }) // a POST spared in error ends before server.Close waits for it
	fetch := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(fetch.CloseIdleConnections)
	client, err := NewStreamableHTTP(server.URL, WithHTTPHeaderFunc(func(ctx context.Context) map[string]string {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, other.URL, nil)
		if resp, err := fetch.Do(req); err == nil {
			_ = resp.Body.Close()
		}
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := sendCall(t.Context(), client, 1); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return held.Load() == 1 }, func() string { return "the answer's POST never reached the server" })
	closeWithin(t, client, readerHeldTimeout)
	if n := len(client.sparedSlots); n != 0 {
		t.Fatalf("Close's cut spared %d answer POSTs whose responses had not begun; want 0", n)
	}
	waitUntil(t, func() bool { return held.Load() == 0 }, func() string { return "the server still holds the answer's POST Close cut" })
}

// wrappingClient is a client of serverURL on a RoundTripper wrapping the
// transport that calls before, as a token or discovery RoundTripper would
// make a request of its own, on each answer's POST before it goes out.
func wrappingClient(t *testing.T, serverURL string, before func(*http.Request)) *StreamableHTTP {
	t.Helper()
	inner := &http.Transport{}
	t.Cleanup(inner.CloseIdleConnections)
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && httptrace.ContextClientTrace(req.Context()) != nil {
			before(req)
		}
		return inner.RoundTrip(req)
	})
	client, err := NewStreamableHTTP(serverURL, WithHTTPBasicClient(&http.Client{Transport: rt}))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// fetchOn GETs url with fetch on ctx and closes the response.
func fetchOn(ctx context.Context, fetch *http.Client, url string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return
	}
	if resp, err := fetch.Do(req); err == nil {
		_ = resp.Body.Close()
	}
}

// A request a wrapping RoundTripper makes with the answer POST's context is
// traced as the POST is (sendHTTP): its first response byte marks the POST
// begun, so Close's cut spares a POST the server holds unanswered. The spare
// costs that POST's slot of sparedSlots until its answerTimeout, no longer.
func TestStreamableHTTP_AWrappingRoundTrippersRequestSparesAnAnswerForItsTimeoutAtMost(t *testing.T) {
	var held atomic.Int32
	var arrived atomic.Int64 // when the answer's POST reached the server
	release := make(chan struct{})
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(other.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body["method"] {
		case "tools/call":
			pingThenResult(w, body["id"])
		case nil:
			arrived.CompareAndSwap(0, time.Now().UnixNano())
			held.Add(1)
			defer held.Add(-1)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	fetch := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(fetch.CloseIdleConnections)
	client := wrappingClient(t, server.URL, func(req *http.Request) { fetchOn(req.Context(), fetch, other.URL) })
	client.answerTimeout = 2 * time.Second
	t.Cleanup(func() { _ = client.Close() })
	if err := sendCall(t.Context(), client, 1); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return held.Load() == 1 }, func() string { return "the answer's POST never reached the server" })
	closeWithin(t, client, readerHeldTimeout)
	// Close's cut spared the POST the server holds, unless the POST's timeout
	// ended it first, which a slow Close allows.
	if time.Since(time.Unix(0, arrived.Load())) < client.answerTimeout-200*time.Millisecond {
		if n := len(client.sparedSlots); n != 1 {
			t.Fatalf("Close's cut spared %d answer POSTs; want 1, the one the server holds", n)
		}
	}
	// The POST's timeout began before it reached the server, so it ends
	// within answerTimeout of that, and slack is for the scheduler.
	const slack = 500 * time.Millisecond
	deadline := time.Unix(0, arrived.Load()).Add(client.answerTimeout + slack)
	for held.Load() != 0 || len(client.sparedSlots) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%v after the answer's POST reached the server, %v past its timeout of %v, the server holds %d answer POSTs and %d spared slots are taken; want 0 and 0",
				time.Since(time.Unix(0, arrived.Load())), time.Since(deadline)+slack, client.answerTimeout, held.Load(), len(client.sparedSlots))
		}
		time.Sleep(time.Millisecond)
	}
}

// A request such a RoundTripper makes on context.WithoutCancel of the POST's
// context, as an OAuth refresh does, outlives the POST's cut, and its first
// response byte after the cut holds its reader (holdCutReader). The round
// trip waits for that request, so it cannot end the hold: the timer does, at
// a tenth of closeAnswersTimeout.
func TestStreamableHTTP_AWrappingRoundTrippersDetachedRequestIsHeldForTheHoldsTimerAtMost(t *testing.T) {
	entered, cut := make(chan struct{}), make(chan struct{})
	var wrote atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-cut:
		case <-r.Context().Done():
			return
		}
		wrote.Store(time.Now().UnixNano())
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(other.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["method"] == "tools/call" {
			pingThenResult(w, body["id"])
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	fetch := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(fetch.CloseIdleConnections)
	var once sync.Once
	fetched := make(chan time.Duration, 1)
	client := wrappingClient(t, server.URL, func(req *http.Request) {
		once.Do(func() {
			go func() {
				<-req.Context().Done() // the cut, once cutPost has marked the POST cut
				close(cut)
			}()
			close(entered)
			fetchOn(context.WithoutCancel(req.Context()), fetch, other.URL)
			fetched <- time.Duration(time.Now().UnixNano() - wrote.Load())
		})
	})
	t.Cleanup(func() { _ = client.Close() })
	if err := sendCall(t.Context(), client, 1); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(readerHeldTimeout):
		t.Fatal("the answer's POST never reached its RoundTripper")
	}
	client.stopAnswering()
	select {
	case held := <-fetched:
		if held > closeAnswersTimeout/5 {
			t.Fatalf("the reader of the RoundTripper's request was held %v after the answer's cut; want a tenth of %v, and a fifth at most", held, closeAnswersTimeout)
		}
	case <-time.After(readerHeldTimeout):
		t.Fatal("the RoundTripper's request never returned: its reader waits for the round trip that waits for it")
	}
}

// blockingHandler is a slog.Handler whose Handle of a message holding line
// waits until until is closed, as a slow log handler would.
type blockingHandler struct {
	recordingHandler
	line  string
	until <-chan struct{}
}

func (h *blockingHandler) Handle(ctx context.Context, r slog.Record) error {
	if strings.Contains(r.Message, h.line) {
		<-h.until
	}
	return h.recordingHandler.Handle(ctx, r)
}

func (h *blockingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *blockingHandler) WithGroup(string) slog.Handler      { return h }

// The hold of the reader of an answer cut before its response ends once the
// POST's round trip has returned, not once its failure is logged: else a slow
// log handler holds the reader with it, on HTTP/2 the connection's. In the
// bubble the hold's timer fires only once every goroutine waits, so a hold
// that waits for the log line ends a tenth of closeAnswersTimeout late.
func TestStreamableHTTP_TheHoldOfACutReaderEndsWithItsRoundTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var roundTripped, released time.Time
		hookReturned := make(chan struct{})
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
				roundTripped = time.Now()
				go func() {
					trace.GotFirstResponseByte()
					released = time.Now()
					close(hookReturned)
				}()
				return nil, context.Cause(req.Context())
			default:
				return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody, Request: req}, nil
			}
		})
		logs := &blockingHandler{line: failedAnswerPOST, until: hookReturned}
		client, err := NewStreamableHTTP("http://mcp.test", WithHTTPBasicClient(&http.Client{Transport: rt}), WithLogger(slog.New(logs)))
		if err != nil {
			t.Fatal(err)
		}
		if err := sendCall(t.Context(), client, 1); err != nil {
			t.Fatal(err)
		}
		_ = client.Close()
		<-hookReturned
		if d := released.Sub(roundTripped); d != 0 {
			t.Fatalf("the reader of the cut answer's response was held %v past its round trip's return; want 0", d)
		}
	})
}
