package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An Mcp-Param-* value that is not plain header-safe ASCII travels
// Base64-wrapped (Transports.md row 32). Sent raw it is refused with 400 and
// -32020, even when it equals the body's (row 34), and the tool does not run.
func TestParamHeaders_RawNonASCIIValueIsRejected(t *testing.T) {
	srv := newHeaderToolServer(t)
	for _, value := range []string{"café", "東京"} {
		t.Run(value, func(t *testing.T) {
			response := postWithHeaders(t, srv.URL,
				map[string]any{"region": value},
				map[string]string{mcp.HeaderParamPrefix + "Region": value},
			)
			assert.Equal(t, http.StatusBadRequest, response.StatusCode)
			message := decodeJSONRPC(t, response)
			require.Nil(t, message["result"], "the tool ran")
			errDetails := message["error"].(map[string]any)
			assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
			assert.Equal(t, "header mismatch: Mcp-Param-Region: invalid characters", errDetails["message"])
		})
	}

	// The same value Base64-wrapped, as the client sends it, goes through.
	encoded, ok := mcp.EncodeHeaderValue("café")
	require.True(t, ok)
	response := postWithHeaders(t, srv.URL,
		map[string]any{"region": "café"},
		map[string]string{mcp.HeaderParamPrefix + "Region": encoded},
	)
	require.Equal(t, http.StatusOK, response.StatusCode)
	result := decodeJSONRPC(t, response)["result"].(map[string]any)
	assert.Equal(t, "ran in café", result["content"].([]any)[0].(map[string]any)["text"])
}

// Mcp-Name is held to the same rule: a prompt named café is fetched with its
// name Base64-wrapped, and a raw name is refused before the prompt is served.
func TestModernProtocol_RawNonASCIINameIsRejected(t *testing.T) {
	mcpServer := NewMCPServer("names", "1.0.0", WithPromptCapabilities(true))
	served := 0
	mcpServer.AddPrompt(mcp.NewPrompt("café"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		served++
		return &mcp.GetPromptResult{Messages: []mcp.PromptMessage{}}, nil
	})
	httpServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	t.Cleanup(httpServer.Close)

	get := func(name string) *http.Response {
		body, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": mcp.MethodPromptsGet,
			"params": map[string]any{"name": "café", "_meta": modernMeta()},
		})
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL, bytes.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
		request.Header.Set(mcp.HeaderMethod, string(mcp.MethodPromptsGet))
		request.Header.Set(mcp.HeaderName, name)
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		t.Cleanup(func() { _ = response.Body.Close() })
		return response
	}

	response := get("café")
	assert.Equal(t, http.StatusBadRequest, response.StatusCode)
	errDetails := decodeJSONRPC(t, response)["error"].(map[string]any)
	assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
	assert.Equal(t, "header mismatch: Mcp-Name: invalid characters", errDetails["message"])
	assert.Zero(t, served, "the prompt was served")

	encoded, ok := mcp.EncodeHeaderValue("café")
	require.True(t, ok)
	assert.Equal(t, http.StatusOK, get(encoded).StatusCode)
	assert.Equal(t, 1, served)
}
