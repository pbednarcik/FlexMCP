package server

import (
	"context"
	"net/http"
	"unicode/utf8"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/pbednarcik/flexmcp/tracing"
)

const (
	attrMethod          = "mcp.method"
	attrToolName        = "mcp.tool.name"
	attrSessionID       = "mcp.session.id"
	attrProtocolVersion = "mcp.protocol.version"

	// otherMethod names a method the server does not serve, in spans and log
	// lines alike: the client chooses the method, and a name per method it
	// invents would let one client make as many span names, and as many
	// series of the metrics derived from them, as it sends requests.
	otherMethod = "_OTHER"
	// maxTelemetryText bounds the text a span or a log line repeats that the
	// server did not fix itself: the client's, or a handler's error, which may
	// repeat the client's. A tracing SDK bounds attribute values at most,
	// never a span's name or status.
	maxTelemetryText = 256
)

// telemetryMethod is method as spans and log lines name it: itself when
// dispatchRequest has a case for it, otherMethod otherwise.
func telemetryMethod(method string) string {
	if dispatchedMethod(mcp.MCPMethod(method)) {
		return method
	}
	return otherMethod
}

// boundedText is s cut to at most maxTelemetryText bytes, at a rune's start.
func boundedText(s string) string {
	if len(s) <= maxTelemetryText {
		return s
	}
	cut := maxTelemetryText
	for back := 0; back < utf8.UTFMax-1 && !utf8.RuneStart(s[cut]); back++ {
		cut--
	}
	return s[:cut]
}

// truncatedError is an error whose text is cut to maxTelemetryText; it
// unwraps to the error it cuts.
type truncatedError struct {
	text string
	err  error
}

func (e *truncatedError) Error() string { return e.text }

func (e *truncatedError) Unwrap() error { return e.err }

// recordBoundedError marks span failed with err, in its status and an
// exception event, err's text cut to maxTelemetryText.
func recordBoundedError(span tracing.Span, err error) {
	text := err.Error()
	if len(text) > maxTelemetryText {
		text = boundedText(text)
		err = &truncatedError{text: text, err: err}
	}
	span.SetStatus(tracing.StatusError, text)
	span.RecordError(err)
}

// WithTracer installs a tracer on the server. Spans:
//
//   - mcp.<method> (server) around every dispatched JSON-RPC method;
//     mcp._OTHER for a method the server does not serve
//   - tool.<name> (internal) around every tool handler invocation
//
// Span attributes: mcp.method (_OTHER for a method the server does not
// serve), mcp.tool.name (tools/call), mcp.session.id (when set),
// mcp.protocol.version (from the Mcp-Protocol-Version header). The
// protocol version, a status description and an exception's message are
// cut to 256 bytes.
//
// A span's status carries error text: the mcp.<method> span's, the message
// the client is sent for a failed request; the tool.<name> span's, the tool
// handler's own error, also recorded as an exception event. A handler's
// error text may name hosts, paths or credentials, and it reaches the
// client only when the handler marks it with NewHandlerError, but it
// reaches every span exporter: a deployment that exports spans to another
// party sends it there, cut to 256 bytes. An error longer than that is
// recorded as an error of its first 256 bytes that unwraps to it, so for
// such an error the exception's type (exception.type) names that wrapper,
// not the handler's error.
//
// For end-to-end propagation install a Propagator with WithPropagator as
// well. Tool-handler panics surface in span status only when paired with
// WithRecovery. A nil tracer is treated as a no-op.
func WithTracer(tracer tracing.Tracer) ServerOption {
	if tracer == nil {
		tracer = tracing.NoopTracer()
	}
	return func(s *MCPServer) {
		s.tracer = tracer
		s.toolMiddlewareMu.Lock()
		s.toolHandlerMiddlewares = append(s.toolHandlerMiddlewares, toolTracingMiddleware(tracer))
		s.toolMiddlewareMu.Unlock()
	}
}

// WithPropagator installs a propagator that extracts trace context from
// inbound request headers. A nil propagator is treated as a no-op.
func WithPropagator(p tracing.Propagator) ServerOption {
	if p == nil {
		p = tracing.NoopPropagator()
	}
	return func(s *MCPServer) {
		s.propagator = p
	}
}

// WithMetaPropagator installs a propagator that extracts trace context from
// the MCP _meta property bag of inbound requests (per SEP-414). It covers
// all transports including stdio, where HTTP headers are unavailable.
// A nil propagator is treated as a no-op, which costs a request nothing:
// its _meta is not decoded.
func WithMetaPropagator(p tracing.MetaPropagator) ServerOption {
	if p == nil {
		p = tracing.NoopMetaPropagator()
	}
	return func(s *MCPServer) {
		s.metaPropagator = p
	}
}

// extractMeta extracts trace context from the _meta bag into ctx.
// It is a no-op when no MetaPropagator is installed or meta is nil.
func (s *MCPServer) extractMeta(ctx context.Context, meta *mcp.Meta) context.Context {
	p := s.metaPropagator
	if p == nil {
		return ctx
	}
	return p.ExtractMeta(ctx, meta)
}

// extractsMeta reports whether a meta propagator other than the no-op is
// installed: only then is a request's _meta worth decoding.
func (s *MCPServer) extractsMeta() bool {
	return s.metaPropagator != nil && s.metaPropagator != tracing.NoopMetaPropagator()
}

// noSpan ends a message span that was never started.
func noSpan(mcp.JSONRPCMessage) {}

// startMessageSpan extracts the request's trace context and, when a tracer
// records spans, starts the message's span. With no tracer it returns noSpan
// and allocates nothing.
func (s *MCPServer) startMessageSpan(
	ctx context.Context,
	headers http.Header,
	method string,
) (context.Context, func(mcp.JSONRPCMessage)) {
	if s.propagator != nil {
		ctx = s.propagator.Extract(ctx, headers)
	}
	if s.tracer == nil || s.tracer == tracing.NoopTracer() {
		return ctx, noSpan
	}
	return s.startTracedMessageSpan(ctx, headers, method)
}

func (s *MCPServer) startTracedMessageSpan(
	ctx context.Context,
	headers http.Header,
	method string,
) (context.Context, func(mcp.JSONRPCMessage)) {
	method = telemetryMethod(method)
	attrs := []tracing.Attribute{tracing.String(attrMethod, method)}
	if session := ClientSessionFromContext(ctx); session != nil {
		if id := session.SessionID(); id != "" {
			attrs = append(attrs, tracing.String(attrSessionID, id))
		}
	}
	if v := headers.Get(HeaderKeyProtocolVersion); v != "" {
		attrs = append(attrs, tracing.String(attrProtocolVersion, boundedText(v)))
	}

	ctx, span := s.tracer.Start(ctx, "mcp."+method, tracing.SpanKindServer, attrs...)

	return ctx, func(resp mcp.JSONRPCMessage) {
		if e, ok := resp.(mcp.JSONRPCError); ok {
			span.SetStatus(tracing.StatusError, boundedText(e.Error.Message))
		}
		span.End()
	}
}

func toolTracingMiddleware(tracer tracing.Tracer) ToolHandlerMiddleware {
	return func(next ToolHandlerFunc) ToolHandlerFunc {
		return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			name := request.Params.Name
			parent := tracing.SpanFromContext(ctx)
			parent.SetAttributes(tracing.String(attrToolName, name))

			ctx, span := tracer.Start(ctx, "tool."+name, tracing.SpanKindInternal,
				tracing.String(attrToolName, name),
			)
			defer span.End()

			result, err := next(ctx, request)
			switch {
			case err != nil:
				recordBoundedError(span, err)
			case result != nil && result.IsError:
				const msg = "tool returned error result"
				span.SetStatus(tracing.StatusError, msg)
				parent.SetStatus(tracing.StatusError, msg)
			}
			return result, err
		}
	}
}
