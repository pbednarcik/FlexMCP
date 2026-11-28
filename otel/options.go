package otel

import (
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/pbednarcik/flexmcp/client"
	"github.com/pbednarcik/flexmcp/server"
)

// WithServerTracing installs an OpenTelemetry tracer, a W3C TraceContext header
// propagator, and a W3C TraceContext _meta propagator (SEP-414) on the server.
//
// The propagators trust the trace context a request carries, in its
// traceparent header or its _meta (the header's when both carry a valid
// one): the server's spans join the client's trace, and under a ParentBased
// sampler, the SDK's default, the client's sampled flag decides whether
// they are recorded. At a trust boundary, use WithServerTracingPropagator
// with a propagator that extracts no remote parent, such as
// propagation.NewCompositeTextMapPropagator(), or give the tracer's
// provider a sampler that does not follow a remote parent.
//
// A client's trace state (tracestate) is carried as it came, bounded only
// by the W3C parser, on the span context of every span of the request,
// under any of the SDK's samplers; a propagator that extracts no remote
// parent drops it too.
func WithServerTracing(t trace.Tracer) server.ServerOption {
	tracer := NewTracer(t)
	propagator := NewPropagator()
	metaPropagator := NewMetaPropagator()
	return func(s *server.MCPServer) {
		server.WithTracer(tracer)(s)
		server.WithPropagator(propagator)(s)
		server.WithMetaPropagator(metaPropagator)(s)
	}
}

// WithServerTracingPropagator is WithServerTracing with a caller-supplied
// TextMapPropagator used for both HTTP header and _meta propagation.
func WithServerTracingPropagator(t trace.Tracer, p propagation.TextMapPropagator) server.ServerOption {
	tracer := NewTracer(t)
	propagator := WrapPropagator(p)
	metaPropagator := WrapMetaPropagator(p)
	return func(s *server.MCPServer) {
		server.WithTracer(tracer)(s)
		server.WithPropagator(propagator)(s)
		server.WithMetaPropagator(metaPropagator)(s)
	}
}

// WithServerMetaPropagator installs a _meta propagator (SEP-414) with a
// caller-supplied TextMapPropagator on the server.
func WithServerMetaPropagator(p propagation.TextMapPropagator) server.ServerOption {
	metaPropagator := WrapMetaPropagator(p)
	return server.WithMetaPropagator(metaPropagator)
}

// WithClientTracing installs an OpenTelemetry tracer, a W3C TraceContext header
// propagator, and a W3C TraceContext _meta propagator (SEP-414) on the client.
func WithClientTracing(t trace.Tracer) client.ClientOption {
	tracer := NewTracer(t)
	propagator := NewPropagator()
	metaPropagator := NewMetaPropagator()
	return func(c *client.Client) {
		client.WithTracer(tracer)(c)
		client.WithPropagator(propagator)(c)
		client.WithMetaPropagator(metaPropagator)(c)
	}
}

// WithClientTracingPropagator is WithClientTracing with a caller-supplied
// TextMapPropagator used for both HTTP header and _meta propagation.
func WithClientTracingPropagator(t trace.Tracer, p propagation.TextMapPropagator) client.ClientOption {
	tracer := NewTracer(t)
	propagator := WrapPropagator(p)
	metaPropagator := WrapMetaPropagator(p)
	return func(c *client.Client) {
		client.WithTracer(tracer)(c)
		client.WithPropagator(propagator)(c)
		client.WithMetaPropagator(metaPropagator)(c)
	}
}

// WithClientMetaPropagator installs a _meta propagator (SEP-414) with a
// caller-supplied TextMapPropagator on the client.
func WithClientMetaPropagator(p propagation.TextMapPropagator) client.ClientOption {
	metaPropagator := WrapMetaPropagator(p)
	return client.WithMetaPropagator(metaPropagator)
}
