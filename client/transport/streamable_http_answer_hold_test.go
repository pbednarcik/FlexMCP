package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// unheldUntil waits until done holds, failing t once one of t's goroutines
// is held in holdCutReader meanwhile: no cut was made, so no reader of a
// response may wait for its POST.
func unheldUntil(t *testing.T, done func() bool, why string) {
	t.Helper()
	deadline := time.Now().Add(readerHeldTimeout)
	for !done() {
		if n := framesIn(t, "holdCutReader+"); n != 0 {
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
				return taken.Load() == 1 && framesIn(t, "(*StreamableHTTP).sendReaderAnswers+") == 0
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
			return taken.Load() == 1 && framesIn(t, "(*StreamableHTTP).sendReaderAnswers+") == 0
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
			return refreshed.Load() == 1 && framesIn(t, "(*StreamableHTTP).sendReaderAnswers+") == 0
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
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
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
