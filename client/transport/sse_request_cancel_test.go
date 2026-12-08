package transport

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// endsWithoutDone is a context whose Done never fires and which end ends: a
// select on it takes only its other cases, as one does that finds them ready
// as the context ends.
type endsWithoutDone struct {
	context.Context
	ended atomic.Bool
}

func (*endsWithoutDone) Done() <-chan struct{} { return nil }

func (c *endsWithoutDone) Err() error {
	if c.ended.Load() {
		return context.Canceled
	}
	return nil
}

func (c *endsWithoutDone) end() { c.ended.Store(true) }

// endedWithoutDone is an endsWithoutDone of parent that has ended already, so
// that a select on it takes only its other cases.
func endedWithoutDone(parent context.Context) *endsWithoutDone {
	c := &endsWithoutDone{Context: parent}
	c.end()
	return c
}

// awaitStreamEnd waits until c's reader has settled the end of its stream,
// which fails the pending requests under lifecycleMu.
func awaitStreamEnd(t *testing.T, c *SSE) {
	t.Helper()
	require.Eventually(t, c.ended.Load, 5*time.Second, time.Millisecond, "the stream ended")
	c.lifecycleMu.Lock()
	c.lifecycleMu.Unlock() //nolint:staticcheck // a barrier: the end is settled under it
}

// A request's context is often the one Start was given, whose end ends the
// stream and closes the request's channel as the context ends; the wait may
// take either. A request whose context has ended fails with the context's
// error and the transport's, after what ended the stream; one whose context
// lives fails as before. The ended context here never fires Done, so the
// wait takes the closed channel.
func TestSSE_ACancelledRequestWhoseStreamEndedFailsWithTheCancel(t *testing.T) {
	cases := []struct {
		name      string
		cancelled bool
		tooLarge  bool // the stream ends on an event over the bound, not with Start's context
		want      string
	}{
		{"cancelled", true, false, "connection has been closed: context canceled"},
		{"cancelled, an event over the bound", true, true, "connection has been closed: " + ErrMessageTooLarge.Error() + ": context canceled"},
		{"live", false, false, "connection has been closed"},
		{"live, an event over the bound", false, true, "connection has been closed: " + ErrMessageTooLarge.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := newScriptedSSEServer()
			httpServer := httptest.NewServer(server)
			t.Cleanup(httpServer.Close)
			c, err := NewSSE(httpServer.URL, WithMaxMessageBytes(testBound), WithResponseTimeout(5*time.Second))
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Close() })
			startCtx, endStart := context.WithCancel(t.Context())
			defer endStart()
			require.NoError(t, c.Start(startCtx))

			ended := &endsWithoutDone{Context: t.Context()}
			ctx := t.Context()
			if tc.cancelled {
				ctx = ended
			}
			c.testHookAwaitResponse = func() {
				ended.end()
				if tc.tooLarge {
					server.events <- messageEvent(answerOfSize(testBound + 1))
				} else {
					endStart()
				}
				awaitStreamEnd(t, c)
			}

			response, err := c.SendRequest(ctx, request7)
			require.Nil(t, response)
			require.EqualError(t, err, tc.want)
			assert.ErrorIs(t, err, errConnectionClosed)
			if tc.cancelled {
				assert.ErrorIs(t, err, context.Canceled)
			}
			if tc.tooLarge {
				assert.ErrorIs(t, err, ErrMessageTooLarge)
			}
		})
	}
}

// cutByTheEnd is a client's transport whose POST the stream's end cuts
// short: it ends the stream, waits until the end has cut the POST and been
// settled, and then fails the POST, or the read of its error's body.
type cutByTheEnd struct {
	rt       http.RoundTripper
	body     bool
	endIt    func()
	awaitEnd func()
}

func (p cutByTheEnd) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPost {
		return p.rt.RoundTrip(r)
	}
	cut := func() error {
		p.endIt()
		<-r.Context().Done()
		p.awaitEnd()
		return r.Context().Err()
	}
	if !p.body {
		return nil, cut()
	}
	body := readerFunc(func([]byte) (int, error) { return 0, cut() })
	return &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}, Body: io.NopCloser(body), Request: r}, nil
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// The same while the POST is in flight, with one context for Start and the
// send: its cancel ends the stream, the end cuts the POST short, and the
// POST may fail after the end is settled. A request fails with the end and
// the cancel, whether the POST waited for its answer or read an error's
// body, and so does a notification; when only Start's context ends, with the
// end as before.
func TestSSE_ACancelledSendWhosePOSTTheEndCutShortFailsWithTheCancel(t *testing.T) {
	const ended = "the SSE stream has ended: transport closed"
	cases := []struct {
		name         string
		notification bool
		body         bool
		cancelled    bool
		want         string
	}{
		{"waiting for the answer, cancelled", false, false, true, ended + ": context canceled"},
		{"waiting for the answer, live", false, false, false, ended},
		{"reading an error's body, cancelled", false, true, true, ended + ": context canceled"},
		{"reading an error's body, live", false, true, false, ended},
		{"a notification, cancelled", true, false, true, ended + ": context canceled"},
		{"a notification, live", true, false, false, ended},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			httpServer := httptest.NewServer(newScriptedSSEServer())
			t.Cleanup(httpServer.Close)
			startCtx, endStart := context.WithCancel(t.Context())
			defer endStart()
			ctx := t.Context()
			if tc.cancelled {
				ctx = startCtx
			}
			var c *SSE
			base := &http.Transport{}
			t.Cleanup(base.CloseIdleConnections)
			client := &http.Client{Transport: cutByTheEnd{
				rt:       base,
				body:     tc.body,
				endIt:    endStart,
				awaitEnd: func() { awaitStreamEnd(t, c) },
			}}
			c, err := NewSSE(httpServer.URL, WithHTTPClient(client), WithResponseTimeout(5*time.Second))
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Close() })
			require.NoError(t, c.Start(startCtx))

			if tc.notification {
				err = c.SendNotification(ctx, mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Method: "notifications/initialized"})
			} else {
				var response *JSONRPCResponse
				response, err = c.SendRequest(ctx, request7)
				require.Nil(t, response)
			}
			require.EqualError(t, err, tc.want)
			assert.ErrorIs(t, err, errStreamEnded)
			if tc.cancelled {
				assert.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}

// answerErrors records the err of each answer to a server request that
// failed, which the transport only logs.
type answerErrors struct {
	mu   sync.Mutex
	errs []string
}

func (h *answerErrors) Enabled(context.Context, slog.Level) bool { return true }

func (h *answerErrors) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "Error answering a server request" {
		return nil
	}
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "err" {
			h.mu.Lock()
			h.errs = append(h.errs, a.Value.String())
			h.mu.Unlock()
		}
		return true
	})
	return nil
}

func (h *answerErrors) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *answerErrors) WithGroup(string) slog.Handler      { return h }

func (h *answerErrors) logged() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.errs)
}

// answerHeld is a client's transport that holds an answer's POST until
// Close has ended both the stream and the answer's context, and then fails
// it.
type answerHeld struct {
	rt      http.RoundTripper
	posted  chan struct{}
	answers func() context.Context
}

func (p answerHeld) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPost {
		return p.rt.RoundTrip(r)
	}
	close(p.posted)
	<-r.Context().Done()
	<-p.answers().Done()
	return nil, r.Context().Err()
}

// An answer to a server request goes out on the POST a notification does,
// and its error is only logged. One that Close cuts short, after Close has
// ended the answer's context too, is logged as before: the cancel is a
// send's, and the answer is no send of the caller's.
func TestSSE_AnAnswerCloseCutShortIsLoggedAsBefore(t *testing.T) {
	server := newScriptedSSEServer()
	server.events <- "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":\"p-0\",\"method\":\"ping\"}\n\n"
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	var c *SSE
	posted := make(chan struct{})
	base := &http.Transport{}
	t.Cleanup(base.CloseIdleConnections)
	client := &http.Client{Transport: answerHeld{rt: base, posted: posted, answers: func() context.Context { return c.answers }}}
	logs := &answerErrors{}
	c, err := NewSSE(httpServer.URL, WithHTTPClient(client), WithSSELogger(slog.New(logs)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Start(t.Context()))
	select {
	case <-posted:
	case <-time.After(5 * time.Second):
		t.Fatal("the ping was never answered")
	}

	require.NoError(t, c.Close())
	require.Eventually(t, func() bool { return len(logs.logged()) > 0 }, 5*time.Second, time.Millisecond, "the answer's failure was not logged")
	assert.Equal(t, []string{"transport has been closed"}, logs.logged())
}

// sseRefusal is how a legacy SSE send finds its transport over: Close ran,
// or the stream ended, before the send's first check or between it and the
// request's registration, which the header function runs between.
type sseRefusal struct {
	name         string
	registration bool
	closed       bool
	want         string
}

var sseRefusals = []sseRefusal{
	{"closed before the send", false, true, "transport has been closed"},
	{"ended before the send", false, false, "the SSE stream has ended: transport closed"},
	{"closed before the registration", true, true, "transport has been closed"},
	{"ended before the registration", true, false, "the SSE stream has ended: transport closed"},
}

// refusedSSE is an SSE transport started on its own context and armed to end
// as rf says: before send runs, or from its header function. cancel, when
// not nil, runs first, ending the send's context.
func refusedSSE(t *testing.T, rf sseRefusal, cancel func()) (c *SSE, send func()) {
	t.Helper()
	httpServer := httptest.NewServer(newScriptedSSEServer())
	t.Cleanup(httpServer.Close)
	startCtx, endStart := context.WithCancel(t.Context())
	t.Cleanup(endStart)
	end := func() {
		if cancel != nil {
			cancel()
		}
		if rf.closed {
			_ = c.Close()
			return
		}
		endStart()
		awaitStreamEnd(t, c)
	}
	var armed atomic.Bool
	c, err := NewSSE(httpServer.URL, WithResponseTimeout(5*time.Second), WithHeaderFunc(func(context.Context) map[string]string {
		if armed.Swap(false) {
			end()
		}
		return nil
	}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Start(startCtx))
	return c, func() {
		if rf.registration {
			armed.Store(true)
			return
		}
		end()
	}
}

// A legacy SSE request refused because Close ran or the stream ended fails
// with the transport's error first, closed before ended, and with the end
// of its context after it once that has ended: a request's context is often
// the one Start was given, whose end ends the stream. One whose context
// lives fails as before.
func TestSSE_ACancelledRequestRefusedAfterTheEndFailsWithTheCancel(t *testing.T) {
	for _, rf := range sseRefusals {
		for _, cancelled := range []bool{true, false} {
			name := rf.name + ", live"
			if cancelled {
				name = rf.name + ", cancelled"
			}
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var ends func()
				if cancelled {
					ends = cancel
				}
				c, send := refusedSSE(t, rf, ends)
				send()

				response, err := c.SendRequest(ctx, request7)
				require.Nil(t, response)
				want := rf.want
				if cancelled {
					want += ": context canceled"
					assert.ErrorIs(t, err, context.Canceled)
				}
				require.EqualError(t, err, want)
				assert.ErrorIs(t, err, ErrTransportClosed)
			})
		}
	}
}

// The same for a notification, which the transport refuses once Close ran
// or the stream ended.
func TestSSE_ACancelledNotificationRefusedAfterTheEndFailsWithTheCancel(t *testing.T) {
	for _, rf := range sseRefusals[:2] {
		for _, cancelled := range []bool{true, false} {
			name := rf.name + ", live"
			if cancelled {
				name = rf.name + ", cancelled"
			}
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var ends func()
				if cancelled {
					ends = cancel
				}
				c, send := refusedSSE(t, rf, ends)
				send()

				err := c.SendNotification(ctx, mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Method: "notifications/initialized"})
				want := rf.want
				if cancelled {
					want += ": context canceled"
					assert.ErrorIs(t, err, context.Canceled)
				}
				require.EqualError(t, err, want)
				assert.ErrorIs(t, err, ErrTransportClosed)
			})
		}
	}
}
