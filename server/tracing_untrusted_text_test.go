package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/pbednarcik/flexmcp/tracing"
)

// textTracer keeps every text a span is given: its name, its attributes and
// its status description.
type textTracer struct {
	texts map[string]string
}

func (r *textTracer) Start(ctx context.Context, name string, _ tracing.SpanKind, attrs ...tracing.Attribute) (context.Context, tracing.Span) {
	r.texts["name"] = name
	for _, a := range attrs {
		r.texts[a.Key] = a.Value
	}
	return ctx, textSpan{r}
}

type textSpan struct{ r *textTracer }

func (s textSpan) SetAttributes(attrs ...tracing.Attribute) {
	for _, a := range attrs {
		s.r.texts[a.Key] = a.Value
	}
}
func (s textSpan) RecordError(err error) { s.r.texts["exception"] = err.Error() }
func (s textSpan) SetStatus(_ tracing.StatusCode, description string) {
	s.r.texts["status"] = description
}
func (textSpan) End() {}

// The method, the protocol version header and an error's message are the
// client's text where a span repeats them: the span names an unserved method
// _OTHER and cuts the rest to the bound.
func TestMessageSpan_RepeatsAtMostTheBoundOfClientText(t *testing.T) {
	const most = 1 << 10
	long := strings.Repeat("x", 64<<10)
	tr := &textTracer{texts: map[string]string{}}
	s := NewMCPServer("trace-srv", "1.0", WithTracer(tr))

	headers := http.Header{}
	headers.Set(HeaderKeyProtocolVersion, long)
	_, end := s.startMessageSpan(t.Context(), headers, long)
	end(mcp.NewJSONRPCError(mcp.NewRequestId(1), mcp.METHOD_NOT_FOUND, "Method "+long+" not found", nil))

	require.Contains(t, tr.texts, "status")
	for key, want := range map[string]string{"name": "mcp._OTHER", attrMethod: "_OTHER"} {
		got := tr.texts[key]
		assert.Truef(t, got == want, "span %s for a 64 KiB method the server does not serve: want %s, got %d bytes starting %.20q",
			key, want, len(got), got)
	}
	for key, text := range tr.texts {
		assert.LessOrEqualf(t, len(text), most, "span %s of %d bytes, from a 64 KiB text", key, len(text))
	}
}
