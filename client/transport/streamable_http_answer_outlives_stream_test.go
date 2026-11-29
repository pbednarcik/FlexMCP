package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// answerTimeout bounds the wait for an answer the server is owed; it is only
// reached when the answer never comes.
const answerTimeout = 5 * time.Second

// A server request on a call's stream is served beside the call, and the call
// may end first: its stream ends and the handler, cancelled with it, fails.
// The server is still answered, with the request interrupted.
func TestStreamableHTTP_ACancelledHandlerIsStillAnswered(t *testing.T) {
	answers := make(chan map[string]any, 1)
	end := make(chan struct{})
	close(end)
	server := serverRequestsServer(t, []string{`{"jsonrpc":"2.0","id":"srv-1","method":"roots/list"}`}, end,
		func(answer map[string]any) { answers <- answer }, nil)
	client, err := NewStreamableHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	client.SetRequestHandler(func(ctx context.Context, _ JSONRPCRequest) (*JSONRPCResponse, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})

	require.NoError(t, <-callTool(t.Context(), t, client))
	select {
	case answer := <-answers:
		assert.Equal(t, "srv-1", answer["id"])
		assert.Equal(t, mcp.REQUEST_INTERRUPTED, errorCode(answer))
	case <-time.After(answerTimeout):
		t.Fatal("the server request was never answered")
	}
}

// Every answer to a server message is owed even once the context of the
// stream that carried it has ended: a message already read is dispatched
// after the end, and a handler may outlast it. The answer is not cut short
// by that end.
func TestStreamableHTTP_AnAnswerOutlivesTheStreamsContext(t *testing.T) {
	result := func(_ context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
		return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{}`)), nil
	}
	request := JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId("srv-1"), Method: "roots/list"}
	for _, tt := range []struct {
		name string
		// serve hands the client the message on a stream whose context has
		// ended.
		serve   func(ctx context.Context, t *testing.T, client *StreamableHTTP)
		handler func(context.Context, JSONRPCRequest) (*JSONRPCResponse, error)
		code    int
	}{
		{name: "no handler", code: mcp.METHOD_NOT_FOUND},
		{name: "past the bound", code: mcp.INTERNAL_ERROR,
			serve: func(ctx context.Context, t *testing.T, client *StreamableHTTP) {
				client.serverRequests.Store(maxServerRequestsInFlight)
				client.handleIncomingRequest(ctx, request)
			},
			handler: func(context.Context, JSONRPCRequest) (*JSONRPCResponse, error) {
				t.Error("a request past the bound was served")
				return nil, nil
			}},
		{name: "handler error", code: mcp.REQUEST_INTERRUPTED,
			handler: func(ctx context.Context, _ JSONRPCRequest) (*JSONRPCResponse, error) { return nil, ctx.Err() }},
		{name: "handler result", handler: result},
		{name: "handler panic", code: mcp.INTERNAL_ERROR,
			handler: func(context.Context, JSONRPCRequest) (*JSONRPCResponse, error) { panic("handler broke") }},
		{name: "method not a string", code: mcp.INVALID_REQUEST, handler: result,
			serve: streamOf(`{"jsonrpc":"2.0","id":"srv-1","method":5}`)},
		{name: "id unreadable", code: mcp.INVALID_REQUEST, handler: result,
			serve: streamOf(`{"jsonrpc":"2.0","id":null,"method":"roots/list"}`)},
		{name: "not JSON-RPC 2.0", code: mcp.INVALID_REQUEST, handler: result,
			serve: streamOf(`{"jsonrpc":"1.0","id":"srv-1","method":"roots/list"}`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			answers := make(chan map[string]any, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var answer map[string]any
				if r.Method == http.MethodPost && json.NewDecoder(r.Body).Decode(&answer) == nil {
					answers <- answer
				}
				w.WriteHeader(http.StatusAccepted)
			}))
			t.Cleanup(server.Close)
			client, err := NewStreamableHTTP(server.URL)
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			if tt.handler != nil {
				client.SetRequestHandler(tt.handler)
			}
			ended, cancel := context.WithCancel(t.Context())
			cancel()

			if tt.serve != nil {
				tt.serve(ended, t, client)
			} else {
				client.handleIncomingRequest(ended, request)
			}
			select {
			case answer := <-answers:
				assert.Equal(t, tt.code, errorCode(answer), "answer: %v", answer)
			case <-time.After(answerTimeout):
				t.Fatal("the server message was never answered")
			}
		})
	}
}

// streamOf hands the client messages on a stream it has already read in
// full, as a reader holds a message it read before its stream's context
// ended.
func streamOf(messages ...string) func(ctx context.Context, t *testing.T, client *StreamableHTTP) {
	return func(ctx context.Context, _ *testing.T, client *StreamableHTTP) {
		var stream strings.Builder
		for _, message := range messages {
			fmt.Fprintf(&stream, "data: %s\n\n", message)
		}
		_, _ = client.handleSSEResponse(ctx, io.NopCloser(strings.NewReader(stream.String())), nil, client.GetSessionId())
	}
}

// A server that never reads an answer holds what the answer holds, a
// request's slot or the answers the readers queued behind it, only until the
// answer's bound: never for the stream's life. A reader waits only while the
// queue is full, so it reads on once the answers ahead are cut off. The bound
// is shortened here; the wait on it is what is pinned.
func TestStreamableHTTP_AnUnreadAnswerIsBounded(t *testing.T) {
	result := func(_ context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
		return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{}`)), nil
	}
	request := JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId("srv-1"), Method: "roots/list"}
	queued := make([]string, maxReaderAnswersQueued+2)
	for i := range queued {
		queued[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":"srv-%d","method":5}`, i)
	}
	for _, tt := range []struct {
		name    string
		serve   func(ctx context.Context, t *testing.T, client *StreamableHTTP)
		handler func(context.Context, JSONRPCRequest) (*JSONRPCResponse, error)
		slots   int32 // the slots held once the answer is cut off
		// last is the id of the answer that must reach the server, after
		// every answer ahead of it was cut off; "" is any.
		last string
	}{
		{name: "handler panic",
			handler: func(context.Context, JSONRPCRequest) (*JSONRPCResponse, error) { panic("handler broke") }},
		{name: "handler error",
			handler: func(context.Context, JSONRPCRequest) (*JSONRPCResponse, error) { return nil, errors.New("broke") }},
		{name: "handler result", handler: result},
		{name: "no handler"},
		{name: "past the bound", handler: result, slots: maxServerRequestsInFlight,
			serve: func(ctx context.Context, _ *testing.T, client *StreamableHTTP) {
				client.serverRequests.Store(maxServerRequestsInFlight)
				client.handleIncomingRequest(ctx, request)
			}},
		{name: "method not a string", handler: result, serve: streamOf(`{"jsonrpc":"2.0","id":"srv-1","method":5}`)},
		{name: "more queued than the queue holds", handler: result, serve: streamOf(queued...),
			last: fmt.Sprintf("srv-%d", len(queued)-1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			posted, release := make(chan struct{}, 1), make(chan struct{})
			lastPosted := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					return
				}
				var answer map[string]any
				_ = json.NewDecoder(r.Body).Decode(&answer)
				if tt.last != "" && answer["id"] == tt.last {
					close(lastPosted)
				}
				select {
				case posted <- struct{}{}:
				default:
				}
				// The answer is never read: the POST waits for the client to
				// give up on it.
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })
			client, err := NewStreamableHTTP(server.URL)
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			client.answerTimeout = 50 * time.Millisecond
			if tt.handler != nil {
				client.SetRequestHandler(tt.handler)
			}
			serve := tt.serve
			if serve == nil {
				serve = func(ctx context.Context, _ *testing.T, client *StreamableHTTP) {
					client.handleIncomingRequest(ctx, request)
				}
			}

			served := make(chan struct{})
			go func() {
				defer close(served)
				serve(t.Context(), t, client)
			}()
			select {
			case <-posted:
			case <-time.After(answerTimeout):
				t.Fatal("the answer was never posted")
			}
			select {
			case <-served:
			case <-time.After(answerTimeout):
				t.Fatal("the stream's reader was held past the answer's bound")
			}
			require.Eventually(t, func() bool { return client.serverRequests.Load() == tt.slots }, answerTimeout, time.Millisecond,
				"a slot was held past the answer's bound: %d held", client.serverRequests.Load())
			if tt.last != "" {
				select {
				case <-lastPosted:
				case <-time.After(answerTimeout):
					t.Fatalf("the answer to %s never reached the server: the answers ahead of it were not cut off at their bound", tt.last)
				}
			}
		})
	}
}
