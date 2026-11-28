package client

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"unicode/utf8"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/pbednarcik/flexmcp/tracing"
)

const (
	attrMethod = "mcp.method"

	// maxTelemetryText bounds the server's text a span repeats: an error's
	// message is the server's to choose, and a tracing SDK bounds attribute
	// values at most, never a span's status.
	maxTelemetryText = 256
)

// WithTracer installs a tracer on the client. The tracer starts a client-kind
// span around every outgoing JSON-RPC method ("mcp.<method>"). A failed
// request's error is recorded in the span's status and an exception event,
// its text cut to 256 bytes. An error longer than that is recorded as an
// error of its first 256 bytes that unwraps to it, so for such an error the
// exception's type (exception.type) names that wrapper, not the error the
// request returns. For end-to-end propagation install a Propagator with
// WithPropagator as well. A nil tracer is treated as a no-op.
func WithTracer(tracer tracing.Tracer) ClientOption {
	if tracer == nil {
		tracer = tracing.NoopTracer()
	}
	return func(c *Client) {
		c.tracer = tracer
	}
}

// WithPropagator installs a propagator that injects trace context into
// outgoing request headers. A nil propagator is treated as a no-op.
func WithPropagator(p tracing.Propagator) ClientOption {
	if p == nil {
		p = tracing.NoopPropagator()
	}
	return func(c *Client) {
		c.propagator = p
	}
}

// WithMetaPropagator installs a propagator that injects trace context into
// the MCP _meta property bag of outgoing requests (per SEP-414). It covers
// all transports including stdio, where HTTP headers are unavailable.
// A nil propagator is treated as a no-op.
func WithMetaPropagator(p tracing.MetaPropagator) ClientOption {
	if p == nil {
		p = tracing.NoopMetaPropagator()
	}
	// The no-op, given or substituted, injects nothing: a request without
	// a Meta goes out without one.
	injects := reflect.TypeOf(p) != reflect.TypeOf(tracing.NoopMetaPropagator())
	return func(c *Client) {
		c.metaPropagator = p
		c.metaInjects = injects
	}
}

// injectMeta hands the propagator a copy of the request's Meta: the caller
// keeps its own, so a request value reused or shared across goroutines
// carries no trace context from an earlier call and is never written to. A
// request without a Meta is handed none; the propagator makes one if it has
// something to inject. Without a propagator the Meta goes out as it is.
func (c *Client) injectMeta(ctx context.Context, meta *mcp.Meta) *mcp.Meta {
	if !c.metaInjects {
		return meta
	}
	var own *mcp.Meta
	if meta != nil {
		own = &mcp.Meta{ProgressToken: meta.ProgressToken, AdditionalFields: maps.Clone(meta.AdditionalFields)}
	}
	return c.metaPropagator.InjectMeta(ctx, own)
}

func (c *Client) startSendSpan(
	ctx context.Context,
	method string,
	header http.Header,
) (context.Context, http.Header, tracing.Span) {
	tracer := c.tracer
	if tracer == nil {
		tracer = tracing.NoopTracer()
	}
	propagator := c.propagator
	if propagator == nil {
		propagator = tracing.NoopPropagator()
	}

	// The no-op tracer names no span and the no-op propagator injects
	// nothing: neither the name and attribute nor a header of the request's
	// own is made for them.
	var span tracing.Span
	if tracer == tracing.NoopTracer() {
		ctx, span = tracer.Start(ctx, method, tracing.SpanKindClient)
	} else {
		ctx, span = tracer.Start(ctx, "mcp."+method, tracing.SpanKindClient,
			tracing.String(attrMethod, method),
		)
	}
	if propagator == tracing.NoopPropagator() {
		return ctx, header, span
	}

	if header == nil {
		header = make(http.Header)
	} else {
		header = header.Clone()
	}
	propagator.Inject(ctx, header)

	return ctx, header, span
}

// endSendSpan ends span, failed with err when it is not nil, err's text cut
// to maxTelemetryText.
func endSendSpan(span tracing.Span, err error) {
	if err != nil {
		text := err.Error()
		if len(text) > maxTelemetryText {
			text = boundedText(text)
			err = &truncatedError{text: text, err: err}
		}
		span.SetStatus(tracing.StatusError, text)
		span.RecordError(err)
	}
	span.End()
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
