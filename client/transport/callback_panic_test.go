package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/pbednarcik/flexmcp/server"
)

// callbackPanicChild names the callback TestCallbackPanicChildProcess makes
// panic, in a child process of this test binary: a panic nothing recovers
// ends the process.
const callbackPanicChild = "FLEXMCP_CALLBACK_PANIC_CHILD"

// callbackPanicSurvived is what the child prints once the transport has gone
// on past the callback's panic.
const callbackPanicSurvived = "the transport went on past the callback's panic"

// A callback registered on a transport that panics on a goroutine of the
// transport's own, a notification or connection-lost handler or the token
// store a refresh reads, is contained: the process lives on, and the
// transport goes on; on Streamable HTTP the stream reads on to the call's
// result.
func TestAPanicInACallbackIsContained(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP notification", "SSE notification", "SSE connection lost", "stdio notification", "in-process notification", "token refresh"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*readerHeldTimeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCallbackPanicChildProcess$", "-test.count=1")
			cmd.Env = append(os.Environ(), callbackPanicChild+"="+kind)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), callbackPanicSurvived) {
				first, _, _ := strings.Cut(string(out), "\n\n")
				t.Fatalf("a panic in the %s callback ended the process, or the transport stopped: %v\n%.2000s", kind, err, first)
			}
		})
	}
}

// TestCallbackPanicChildProcess is the child TestAPanicInACallbackIsContained
// runs; without callbackPanicChild in its environment it does nothing. The
// callback panics the first time; the second call, or the end of the call
// that waited on it, says the transport went on.
func TestCallbackPanicChildProcess(t *testing.T) {
	kind := os.Getenv(callbackPanicChild)
	if kind == "" {
		return
	}
	var calls atomic.Int32
	again := make(chan struct{})
	notified := func(mcp.JSONRPCNotification) {
		if calls.Add(1) == 1 {
			panic("the notification handler panics")
		}
		close(again)
	}
	notification := `{"jsonrpc":"2.0","method":"notifications/message","params":{}}`
	switch kind {
	case "Streamable HTTP notification":
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["method"] != "tools/call" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{}}\n\n", notification, notification, body["id"])
		}))
		defer srv.Close()
		client, err := NewStreamableHTTP(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		client.SetNotificationHandler(notified)
		if _, err := client.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: "tools/call"}); err != nil {
			t.Fatalf("the call whose stream carried the panicking notification failed: %v", err)
		}
	case "SSE notification", "SSE connection lost":
		started := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: endpoint\ndata: /message\n\n")
			if kind == "SSE notification" {
				fmt.Fprintf(w, "event: message\ndata: %s\n\nevent: message\ndata: %s\n\n", notification, notification)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			w.(http.Flusher).Flush()
			<-started // the stream ends once Start has succeeded
		}))
		defer srv.Close()
		client, err := NewSSE(srv.URL + "/sse")
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		client.SetNotificationHandler(notified)
		client.SetConnectionLostHandler(func(error) {
			if calls.Add(1) == 1 {
				panic("the connection-lost handler panics")
			}
		})
		if err := client.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if kind == "SSE connection lost" {
			close(started)
			deadline := time.Now().Add(readerHeldTimeout)
			for calls.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond) // the panic, had it not been contained, ends the process meanwhile
			if calls.Load() == 1 {
				close(again)
			}
		}
	case "stdio notification":
		stdout, serverOut := io.Pipe()
		defer serverOut.Close()
		client := NewIO(stdout, nopWriteCloser{io.Discard}, io.NopCloser(strings.NewReader("")))
		client.SetNotificationHandler(notified)
		if err := client.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		go fmt.Fprintf(serverOut, "%s\n%s\n", notification, notification)
	case "in-process notification":
		hooks := &server.Hooks{}
		sessions := make(chan string, 1)
		hooks.AddOnRegisterSession(func(_ context.Context, session server.ClientSession) {
			session.Initialize()
			sessions <- session.SessionID()
		})
		s := server.NewMCPServer("test", "1", server.WithHooks(hooks))
		client := NewInProcessTransport(s)
		client.SetNotificationHandler(notified)
		if err := client.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		id := <-sessions
		for range 2 {
			if err := s.SendNotificationToSpecificClient(id, "notifications/message", nil); err != nil {
				t.Fatal(err)
			}
		}
	case "token refresh":
		store := &panickingStore{token: &Token{AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Now().Add(-time.Hour)}}
		handler := NewOAuthHandler(OAuthConfig{TokenStore: store})
		ctx, cancel := context.WithTimeout(t.Context(), readerHeldTimeout)
		defer cancel()
		if _, err := handler.GetAuthorizationHeader(ctx); err == nil || ctx.Err() != nil {
			t.Fatalf("the refresh whose token store panicked ended with %v; want its failure", err)
		}
		close(again)
	}
	select {
	case <-again:
		fmt.Println(callbackPanicSurvived)
	case <-time.After(readerHeldTimeout):
		t.Fatal("the transport never went on past the callback's panic")
	}
}

// panickingStore hands out token once, then panics: the refresh reads it
// again, on a goroutine of the handler's own.
type panickingStore struct {
	reads atomic.Int32
	token *Token
}

func (s *panickingStore) GetToken(context.Context) (*Token, error) {
	if s.reads.Add(1) > 1 {
		panic("the token store panics")
	}
	return s.token, nil
}

func (s *panickingStore) SaveToken(context.Context, *Token) error { return nil }
