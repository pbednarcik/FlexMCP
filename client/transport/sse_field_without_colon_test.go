package transport

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// A field line without a colon is that field with an empty value, as SSE
// specifies: a bare "event" names no event, so the response after it is a
// message and reaches its request. The server ends the stream after the
// event, so a response the reader drops fails the request at once instead of
// waiting out a timeout.
func TestSSE_AFieldWithoutAColonHasAnEmptyValue(t *testing.T) {
	server := newScriptedSSEServer()
	server.onPost = func(id json.RawMessage, s *scriptedSSEServer) {
		s.events <- fmt.Sprintf("event: ignored\nevent\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{}}\n\n", id)
		s.end()
	}
	c := startedSSE(t, server, WithResponseTimeout(5*time.Second))

	response, err := c.SendRequest(t.Context(), JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(int64(1)), Method: "tools/list"})
	require.NoError(t, err, "the response after a bare event line was dropped")
	assert.JSONEq(t, "{}", string(response.Result))
}

// The same on Streamable HTTP's reader, for the event and id fields: a bare
// "event" names no event, and a bare "id" clears the cursor a stream resumes
// from.
func TestStreamableHTTP_AFieldWithoutAColonHasAnEmptyValue(t *testing.T) {
	c := &StreamableHTTP{}
	cursor := &sseCursor{}
	var events []string
	body := "id: old-cursor\n\n" +
		"id\n\n" +
		"event: ignored\nevent\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n"
	c.readSSEWithCursor(t.Context(), io.NopCloser(strings.NewReader(body)), cursor, func(event string, _ []byte) {
		events = append(events, event)
	})
	assert.Equal(t, []string{"message"}, events, "a bare event line kept the event named before it")
	assert.Empty(t, cursor.lastEventID, "a bare id line kept the id before it")
}
