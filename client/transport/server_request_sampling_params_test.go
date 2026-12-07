package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A server's sampling/createMessage request reaches a request handler with
// Params decoded as generic values, as ever, and RawSamplingParams the params
// as the server sent them, so a number past float64's precision is still
// there; any other request has no RawSamplingParams. The bytes are the
// request's own, not the read buffer's, which the next line reuses.
func TestServerRequestsCarryTheirSamplingParamsAsSent(t *testing.T) {
	const params = `{"maxTokens":1,"messages":[{"role":"user","content":{"type":"tool_result","toolUseId":"call","content":[],"structuredContent":{"recordId":9007199254740993}}}]}`
	sampling := `{"jsonrpc":"2.0","id":1,"method":"sampling/createMessage","params":` + params + `}`
	// As long as the sampling request, so its line overwrites that one's.
	const rootsShape = `{"jsonrpc":"2.0","id":2,"method":"roots/list","params":{"pad":"%s"}}`
	roots := fmt.Sprintf(rootsShape, strings.Repeat("x", len(sampling)-len(rootsShape)+2))

	check := func(t *testing.T, got map[string]JSONRPCRequest) {
		t.Helper()
		require.Len(t, got, 2)
		request := got["sampling/createMessage"]
		assert.Equal(t, params, string(request.RawSamplingParams), "RawSamplingParams")
		decoded, ok := request.Params.(map[string]any)
		require.True(t, ok, "Params is %T, want the generic values it always was", request.Params)
		assert.Equal(t, float64(1), decoded["maxTokens"])
		assert.Nil(t, got["roots/list"].RawSamplingParams, "RawSamplingParams of roots/list")
	}
	collect := func(handled chan JSONRPCRequest) RequestHandler {
		return func(_ context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
			handled <- request
			return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{}`)), nil
		}
	}
	receive := func(t *testing.T, handled chan JSONRPCRequest) map[string]JSONRPCRequest {
		t.Helper()
		got := map[string]JSONRPCRequest{}
		for range 2 {
			select {
			case request := <-handled:
				got[request.Method] = request
			case <-time.After(5 * time.Second):
				t.Fatalf("the handler got %d of 2 requests", len(got))
			}
		}
		return got
	}

	t.Run("stdio", func(t *testing.T) {
		serverOut, toClient := io.Pipe()
		t.Cleanup(func() { _ = toClient.Close() })
		stdio := NewIO(serverOut, nopWriteCloser{Writer: io.Discard}, nil)
		handled := make(chan JSONRPCRequest, 2)
		stdio.SetRequestHandler(collect(handled))
		require.NoError(t, stdio.Start(t.Context()))
		t.Cleanup(func() { _ = stdio.Close() })
		go func() { _, _ = fmt.Fprintf(toClient, "%s\n%s\n", sampling, roots) }()
		check(t, receive(t, handled))
	})

	t.Run("Streamable HTTP", func(t *testing.T) {
		end := make(chan struct{})
		server := serverRequestsServer(t, []string{sampling, roots}, end, func(map[string]any) {}, nil)
		client, err := NewStreamableHTTP(server.URL)
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
		handled := make(chan JSONRPCRequest, 2)
		client.SetRequestHandler(collect(handled))
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		done := callTool(ctx, t, client)
		got := receive(t, handled)
		close(end)
		require.NoError(t, <-done)
		check(t, got)
	})
}
