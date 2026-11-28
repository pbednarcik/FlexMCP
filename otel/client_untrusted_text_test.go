package otel_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/pbednarcik/flexmcp/server"
)

// A server chooses the error text it answers with, and the client's span
// repeats it in its status and its exception event, where a tracing SDK's
// attribute limit does not reach the status: the client cuts both to the
// bound.
func TestClientTracing_AServerErrorInASpanIsBounded(t *testing.T) {
	tracer, rec := newTestTracer(t)
	srv := server.NewMCPServer("trace-srv", "1.0")
	long := exposedError(strings.Repeat("S", 1<<20))
	srv.AddTool(mcp.Tool{Name: "fail"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, server.NewHandlerError(long)
	})
	c, _ := newTracedInProcessClient(t, srv, tracer)

	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "1"}
	_, err := c.Initialize(t.Context(), initReq)
	require.NoError(t, err)
	since := spansSince(rec)

	req := mcp.CallToolRequest{}
	req.Params.Name = "fail"
	_, err = c.CallTool(t.Context(), req)
	require.Error(t, err)

	const most = 1 << 10
	spans := since()
	require.Len(t, spans, 1)
	span := spans[0]
	require.NotEmpty(t, span.Events(), "the client span records the error as an exception event")
	assert.LessOrEqualf(t, len(span.Status().Description), most,
		"status description of %d bytes, from a 1 MiB server error", len(span.Status().Description))
	for _, event := range span.Events() {
		for _, kv := range event.Attributes {
			assert.LessOrEqualf(t, len(kv.Value.String()), most,
				"event %s %s of %d bytes, from a 1 MiB server error", event.Name, kv.Key, len(kv.Value.String()))
		}
	}
}
