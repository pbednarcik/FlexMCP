package server

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"time"
)

// HTTPRequest is a transport-agnostic view of an incoming MCP HTTP request.
// It contains everything StreamableHTTPServer.Handle needs to process a
// request without depending on net/http server primitives, allowing
// integration with frameworks such as fasthttp/fiber.
//
// All fields are read by Handle but never mutated. Body is fully buffered;
// adapters do not need to keep an io.Reader alive for the duration of
// streaming responses.
type HTTPRequest struct {
	// Method is the HTTP method ("POST", "GET", "DELETE"). Required.
	Method string
	// URL is the request URL. Optional; only Path is consulted by mcp-go and
	// only when WithProtectedResourceMetadata is configured. May be nil.
	URL *url.URL
	// Header carries the request headers. Required.
	Header http.Header
	// Body is the (already buffered) request body. May be nil for GET/DELETE.
	Body []byte
	// Context is the request context. Cancellation is honored for streaming
	// responses. Required.
	Context context.Context

	// original is the *http.Request that originated this HTTPRequest, when
	// the request entered through ServeHTTP. It is forwarded to the hooks
	// such as HTTPContextFunc that take a *http.Request, preserving any
	// request-scoped state (RemoteAddr, TLS, etc.) that the synthesized
	// request from asHTTPRequest cannot reconstruct. Nil when the request
	// entered through Handle.
	original *http.Request
}

// context returns Context, defaulting to context.Background() when nil so
// internal callers don't have to nil-check.
func (r *HTTPRequest) ctx() context.Context {
	if r == nil || r.Context == nil {
		return context.Background()
	}
	return r.Context
}

// header returns Header, defaulting to an empty http.Header when nil.
func (r *HTTPRequest) header() http.Header {
	if r == nil || r.Header == nil {
		return http.Header{}
	}
	return r.Header
}

// asHTTPRequest builds a synthetic *http.Request that exposes the headers,
// URL, and context of r. It is used to remain compatible with APIs that
// accept a *http.Request (HTTPContextFunc) when a caller has reached us
// through Handle.
//
// The returned request has no body; callers must not read it.
func (r *HTTPRequest) asHTTPRequest() *http.Request {
	if r == nil {
		return nil
	}
	if r.original != nil {
		return r.original
	}
	u := r.URL
	if u == nil {
		u = &url.URL{}
	}
	req := &http.Request{
		Method: r.Method,
		URL:    u,
		Header: r.header(),
		Host:   u.Host,
	}
	return req.WithContext(r.ctx())
}

// HTTPResponseWriter is the minimum surface mcp-go needs to write a
// streamable HTTP response. Adapters for fasthttp, fiber, or other transports
// can implement this directly to avoid going through the net/http server
// machinery.
//
// Implementations whose underlying transport buffers the response (and so
// cannot deliver SSE streams) MUST return false from CanStream and SHOULD
// make Flush a no-op. The server uses CanStream to decide whether to
// upgrade a POST response to text/event-stream and whether it serves a
// subscriptions/listen, which is a stream, at all.
type HTTPResponseWriter interface {
	// Header returns the response header map. The same semantics as
	// http.ResponseWriter.Header apply: changes after WriteHeader has been
	// called may be ignored.
	Header() http.Header
	// WriteHeader sends the HTTP status code. It must be called at most once.
	WriteHeader(statusCode int)
	// Write writes raw response bytes. WriteHeader is implicitly called with
	// 200 if it has not been called yet.
	Write(p []byte) (int, error)
	// Flush forwards any buffered bytes to the client. Implementations whose
	// underlying transport cannot stream may make this a no-op, but in that
	// case CanStream MUST return false. An implementation that can tell a
	// flush failed may also provide FlushError() error, as net/http's writer
	// does; the server prefers it, and ends the request's output on failure.
	Flush()
	// CanStream reports whether Flush actually delivers bytes to the client
	// immediately. When false, the server will not upgrade POST responses to
	// SSE, and refuses a subscriptions/listen with 500 and an internal error.
	CanStream() bool
}

// httpResponseWriterAdapter adapts an http.ResponseWriter to
// HTTPResponseWriter. It streams when a layer of the writer can flush, found
// as FlushError finds it.
type httpResponseWriterAdapter struct {
	w         http.ResponseWriter
	canStream bool
}

func newHTTPResponseWriterAdapter(w http.ResponseWriter) *httpResponseWriterAdapter {
	return &httpResponseWriterAdapter{w: w, canStream: canFlush(w)}
}

// canFlush reports whether FlushError reaches a layer of w that flushes: at
// each layer FlushError or Flush, else the layer beneath through Unwrap. A
// wrapper that offers Unwrap is taken to pass a flush through, as
// http.ResponseController takes it.
func canFlush(w http.ResponseWriter) bool {
	for {
		switch t := w.(type) {
		case interface{ FlushError() error }, http.Flusher:
			return true
		case interface{ Unwrap() http.ResponseWriter }:
			w = t.Unwrap()
		default:
			return false
		}
	}
}

func (a *httpResponseWriterAdapter) Header() http.Header         { return a.w.Header() }
func (a *httpResponseWriterAdapter) WriteHeader(status int)      { a.w.WriteHeader(status) }
func (a *httpResponseWriterAdapter) Write(p []byte) (int, error) { return a.w.Write(p) }

// Flush flushes as FlushError does, without its report.
func (a *httpResponseWriterAdapter) Flush() { _ = a.FlushError() }

// FlushError flushes as Flush does and reports a flush that failed, which
// net/http's writer does for a write deadline that passed with the bytes
// still buffered. It flushes the outermost writer that can, as
// http.ResponseController does: at each layer FlushError, then Flush, then
// the layer beneath, so a buffering wrapper's own Flush is not stepped
// over; through a writer that cannot tell, it reports nothing.
func (a *httpResponseWriterAdapter) FlushError() error {
	w := a.w
	for {
		switch t := w.(type) {
		case interface{ FlushError() error }:
			return t.FlushError()
		case http.Flusher:
			t.Flush()
			return nil
		case interface{ Unwrap() http.ResponseWriter }:
			w = t.Unwrap()
		default:
			return nil
		}
	}
}

// SetWriteDeadline sets a deadline for future writes, as
// http.ResponseController would but without its allocations, bounding how
// long a stalled client can block the server. A zero time clears the
// deadline; a writer without deadlines answers http.ErrNotSupported.
func (a *httpResponseWriterAdapter) SetWriteDeadline(t time.Time) error {
	if d, ok := writeDeadlinerOf(a.w); ok {
		return d.SetWriteDeadline(t)
	}
	return http.ErrNotSupported
}

func (a *httpResponseWriterAdapter) CanStream() bool { return a.canStream }

// httpErrorTextHeader sets the conventional headers for plain-text HTTP
// errors, matching net/http's http.Error behavior for response writers that
// don't go through net/http.
func httpErrorTextHeader(h http.Header) {
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
}

// writeHTTPError writes a plain-text error response to w. Modeled after
// net/http's http.Error so the externally observable behavior of Handle
// matches ServeHTTP byte-for-byte.
func writeHTTPError(w HTTPResponseWriter, msg string, code int) {
	httpErrorTextHeader(w.Header())
	// Drop framing headers in case any were already set, mirroring http.Error.
	w.Header().Del("Content-Length")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, msg+"\n")
}

// Handle dispatches a single MCP request through the streamable HTTP state
// machine using transport-agnostic primitives.
//
// This is the framework-agnostic entry point intended for callers integrating
// MCP into HTTP frameworks other than net/http (e.g. fasthttp/fiber). For
// net/http callers, ServeHTTP is the conventional entry point: it makes the
// checks listed below before it serves a request the way Handle does, so a
// net/http handler that calls Handle instead serves without them.
//
// Behavioral notes for callers integrating via Handle:
//
//   - WithStreamableHTTPCORS is NOT applied. Frameworks should use their
//     native CORS middleware.
//   - DNS rebinding protection is NOT applied, nor the Host check
//     WithAllowedHosts turns on, because Handle has no access to the
//     connection's local address. Adapters should apply it themselves,
//     answering 403 Forbidden when a header does not name the server (a
//     loopback name, the connection's address or a listed host): Host on a
//     loopback connection, or on any connection once hosts are listed, and
//     a present Origin on a loopback, private, shared or link-local
//     connection.
//   - WithMaxRequestBodyBytes and WithRequestBodyTimeout are NOT applied:
//     Body arrives read, so the adapter bounds its size and how long it
//     waits for it.
//   - WithProtectedResourceMetadata is NOT applied. The caller should mount
//     the metadata route separately if needed (see
//     NewProtectedResourceMetadataHandler).
//   - WithHTTPContextFunc is honored for backwards compatibility; it receives
//     a synthetic *http.Request derived from r so existing options keep working.
//     Callers may also pre-populate r.Context with any values they need.
//   - GET, HEAD and DELETE answer 405 Method Not Allowed in either era, as
//     through ServeHTTP. When w.CanStream() returns false, POST responses
//     that would otherwise upgrade to text/event-stream stay as a single
//     buffered application/json reply, and a subscriptions/listen is refused
//     with 500 and an internal error.
func (s *StreamableHTTPServer) Handle(w HTTPResponseWriter, r *HTTPRequest) {
	if r == nil {
		writeHTTPError(w, "nil request", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.handlePost(w, r)
	case http.MethodGet:
		s.handleGet(w, r)
	case http.MethodDelete:
		s.handleDelete(w, r)
	case http.MethodHead:
		s.handleHead(w, r)
	default:
		writeHTTPError(w, "404 page not found", http.StatusNotFound)
	}
}
