package otel_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
	otelmcp "github.com/pbednarcik/flexmcp/otel"
	"github.com/pbednarcik/flexmcp/server"
)

// A client chooses the method it sends. Were each method it invents a span
// name of its own, one client could make as many span names as it sends
// requests, and span-derived metrics as many series: methods the server does
// not serve share one name, as OpenTelemetry's RPC conventions record an
// unrecognised method as _OTHER.
func TestServerTracing_UnservedMethodsShareOneSpanName(t *testing.T) {
	tracer, rec := newTestTracer(t)
	s := server.NewMCPServer("trace-srv", "1.0", otelmcp.WithServerTracing(tracer))
	dispatchInitialized(t, s)
	since := spansSince(rec)

	methods := []string{"a/one", "b/two", "c/three"}
	for i, m := range methods {
		resp := s.HandleMessage(t.Context(), fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,"method":%q}`, i+2, m))
		require.NotNil(t, resp)
	}

	spans := since()
	require.Len(t, spans, len(methods))
	for i, span := range spans {
		assert.Equalf(t, "mcp._OTHER", span.Name(),
			"span for unserved method %q: want the shared name mcp._OTHER, got %q", methods[i], span.Name())
		got, _ := attrValue(span, attrMethod)
		assert.Equalf(t, "_OTHER", got, "span for unserved method %q: %s", methods[i], attrMethod)
	}
}

// The text a client chooses (a method, a tool name the server repeats in its
// error) reaches a span's name, attributes and status description. The SDK's
// AttributeValueLengthLimit bounds attributes only, so the server bounds
// what it puts there itself: here 1 KiB, well over any served method or
// error message of the server's own.
func TestServerTracing_ClientTextInASpanIsBounded(t *testing.T) {
	tracer, rec := newTestTracer(t)
	s := server.NewMCPServer("trace-srv", "1.0", otelmcp.WithServerTracing(tracer))
	s.AddTool(mcp.Tool{Name: "echo"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	dispatchInitialized(t, s)
	since := spansSince(rec)

	long := strings.Repeat("x", 64<<10)
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":2,"method":"` + long + `"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"` + long + `","arguments":{}}}`,
	} {
		require.NotNil(t, s.HandleMessage(t.Context(), []byte(body)))
	}

	const most = 1 << 10
	spans := since()
	require.Len(t, spans, 2)
	for _, span := range spans {
		assert.LessOrEqualf(t, len(span.Name()), most, "span name of %d bytes, from a 64 KiB client text", len(span.Name()))
		assert.LessOrEqualf(t, len(span.Status().Description), most,
			"span %.40q: status description of %d bytes, from a 64 KiB client text", span.Name(), len(span.Status().Description))
		for _, kv := range span.Attributes() {
			assert.LessOrEqualf(t, len(kv.Value.String()), most,
				"span %.40q: attribute %s of %d bytes, from a 64 KiB client text", span.Name(), kv.Key, len(kv.Value.String()))
		}
	}
}

// exposedError is a handler error the server sends to the client as it is.
type exposedError string

func (e exposedError) Error() string { return string(e) }
func (e exposedError) JSONRPCError() mcp.JSONRPCError {
	return mcp.JSONRPCError{Error: mcp.NewJSONRPCErrorDetails(mcp.INVALID_PARAMS, string(e), nil)}
}

// A handler's error text is the server's own, but it may repeat what the
// client sent, and spans often leave for another party's backend: the tool
// span's status and exception event, and the request span's status, carry at
// most the bound of it.
func TestServerTracing_AHandlerErrorInASpanIsBounded(t *testing.T) {
	tracer, rec := newTestTracer(t)
	s := server.NewMCPServer("trace-srv", "1.0", otelmcp.WithServerTracing(tracer))
	long := exposedError(strings.Repeat("e", 1<<20))
	s.AddTool(mcp.Tool{Name: "fail"}, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, server.NewHandlerError(long)
	})
	dispatchInitialized(t, s)
	since := spansSince(rec)

	body := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fail","arguments":{}}}`)
	require.NotNil(t, s.HandleMessage(t.Context(), body))

	const most = 1 << 10
	spans := since()
	require.Len(t, spans, 2)
	child := findSpan(spans, "tool.fail")
	require.NotNil(t, child)
	require.NotEmpty(t, child.Events(), "the tool span records the handler's error as an exception event")
	for _, span := range spans {
		assert.LessOrEqualf(t, len(span.Status().Description), most,
			"span %s: status description of %d bytes, from a 1 MiB handler error", span.Name(), len(span.Status().Description))
		for _, event := range span.Events() {
			for _, kv := range event.Attributes {
				assert.LessOrEqualf(t, len(kv.Value.String()), most,
					"span %s: event %s %s of %d bytes, from a 1 MiB handler error", span.Name(), event.Name, kv.Key, len(kv.Value.String()))
			}
		}
	}
}
