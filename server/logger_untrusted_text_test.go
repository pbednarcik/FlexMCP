package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// A method the server does not serve is the client's text: the request line
// names it _OTHER, as the span does, and bounds what of the client's text it
// repeats, so one request cannot make a line of megabytes.
func TestWithLogger_AnUnservedMethodIsLoggedBounded(t *testing.T) {
	var buf bytes.Buffer
	s := NewMCPServer("logger-srv", "1.0", WithLogger(newLoggerCapturingTo(&buf)))

	long := strings.Repeat("x", 64<<10)
	require.NotNil(t, s.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"`+long+`"}`)))

	line := findLine(decodeLines(t, &buf), logMessageRequest)
	require.NotNil(t, line, "expected one %q line", logMessageRequest)
	got, _ := line[logKeyMethod].(string)
	assert.Truef(t, got == "_OTHER", "%s for a 64 KiB method the server does not serve: want _OTHER, got %d bytes starting %.20q",
		logKeyMethod, len(got), got)
	const most = 1 << 10
	for key, value := range line {
		if text, ok := value.(string); ok {
			assert.LessOrEqualf(t, len(text), most, "request line %s of %d bytes, from a 64 KiB method", key, len(text))
		}
	}
}

// The protocol version header and an error's message reach the request line,
// and a handler's error, which may repeat what the client sent, the tool
// line: each is cut to the bound.
func TestWithLogger_RequestAndToolLinesAreBounded(t *testing.T) {
	const most = 1 << 10
	long := strings.Repeat("x", 64<<10)
	var buf bytes.Buffer
	logger := newLoggerCapturingTo(&buf)
	s := NewMCPServer("logger-srv", "1.0", WithLogger(logger))

	headers := http.Header{}
	headers.Set(HeaderKeyProtocolVersion, long)
	end := s.startMessageLog(t.Context(), headers, string(mcp.MethodToolsCall))
	end(mcp.NewJSONRPCError(mcp.NewRequestId(1), mcp.INVALID_PARAMS, long, nil))

	handler := toolLoggingMiddleware(logger)(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, errors.New(long)
	})
	_, err := handler(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "fail"}})
	require.Error(t, err)

	lines := decodeLines(t, &buf)
	for _, msg := range []string{logMessageRequest, logMessageTool} {
		line := findLine(lines, msg)
		require.NotNil(t, line, "expected one %q line", msg)
		for key, value := range line {
			if text, ok := value.(string); ok {
				assert.LessOrEqualf(t, len(text), most, "%s line %s of %d bytes, from a 64 KiB text", msg, key, len(text))
			}
		}
	}
}
