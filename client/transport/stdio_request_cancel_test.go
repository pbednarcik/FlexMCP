package transport

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// awaitDone waits until c's reader has found the server's output ended.
func awaitDone(t *testing.T, c *Stdio) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the reader did not find the server's output ended")
	}
}

// A command transport's child runs on Start's context, which is often the
// request's too: its end kills the child, whose output ends as the request's
// context does, and the wait may take either. A request whose context has
// ended fails with the context's error and ErrTransportClosed; one whose
// context lives fails as before. The ended context here never fires Done, so
// the wait takes the end of the output.
func TestStdio_ACancelledRequestWhoseServerEndedFailsWithTheCancel(t *testing.T) {
	cases := []struct {
		name      string
		cancelled bool
		want      string
	}{
		{"cancelled", true, "transport closed: context canceled"},
		{"live", false, "transport closed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			serverIn, clientOut := io.Pipe()
			clientIn, serverOut := io.Pipe()
			go func() { _, _ = io.Copy(io.Discard, serverIn) }()
			c := NewIO(clientIn, clientOut, io.NopCloser(strings.NewReader("")))
			require.NoError(t, c.Start(t.Context()))
			t.Cleanup(func() {
				_ = c.Close()
				_ = serverIn.Close()
			})

			ended := &endsWithoutDone{Context: t.Context()}
			ctx := t.Context()
			if tc.cancelled {
				ctx = ended
			}
			c.testHookAwaitResponse = func() {
				ended.end()
				_ = serverOut.Close()
				awaitDone(t, c)
			}

			response, err := c.SendRequest(ctx, request7)
			require.Nil(t, response)
			require.EqualError(t, err, tc.want)
			assert.ErrorIs(t, err, ErrTransportClosed)
			if tc.cancelled {
				assert.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}

// stdinCutShort is the stdin of a child that died under the write: it runs
// cut, then fails the write as the closed pipe does.
type stdinCutShort struct{ cut func() }

func (w stdinCutShort) Write([]byte) (int, error) {
	w.cut()
	return 0, io.ErrClosedPipe
}

func (stdinCutShort) Close() error { return nil }

// The same while a request or a notification is written: the cancel kills
// the child and its stdin fails the write, and the child's output may have
// ended before the failure is seen, or not yet. The send fails with the
// failed write and the cancel; with the failed write alone when its context
// lives.
func TestStdio_ACancelledSendWhoseWriteTheEndCutShortFailsWithTheCancel(t *testing.T) {
	const closedPipe = "io: read/write on closed pipe"
	sends := []struct {
		name string
		send func(ctx context.Context, c *Stdio) error
	}{
		{"request", func(ctx context.Context, c *Stdio) error {
			response, err := c.SendRequest(ctx, request7)
			assert.Nil(t, response)
			return err
		}},
		{"notification", func(ctx context.Context, c *Stdio) error {
			return c.SendNotification(ctx, mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Method: "notifications/initialized"})
		}},
	}
	for _, s := range sends {
		for _, outputEnded := range []bool{true, false} {
			for _, cancelled := range []bool{true, false} {
				failed := "failed to write " + s.name + ": " + closedPipe
				name := s.name + ", the output open"
				if outputEnded {
					failed = "failed to write " + s.name + ": transport closed: " + closedPipe
					name = s.name + ", the output ended"
				}
				want := failed
				if cancelled {
					want += ": context canceled"
					name += ", cancelled"
				} else {
					name += ", live"
				}
				t.Run(name, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					clientIn, serverOut := io.Pipe()
					var c *Stdio
					c = NewIO(clientIn, stdinCutShort{cut: func() {
						if cancelled {
							cancel()
						}
						if outputEnded {
							_ = serverOut.Close()
							awaitDone(t, c)
						}
					}}, io.NopCloser(strings.NewReader("")))
					require.NoError(t, c.Start(t.Context()))
					t.Cleanup(func() {
						_ = c.Close()
						_ = serverOut.Close()
					})

					err := s.send(ctx, c)
					require.EqualError(t, err, want)
					assert.Equal(t, outputEnded, errors.Is(err, ErrTransportClosed))
					assert.ErrorIs(t, err, io.ErrClosedPipe)
					if cancelled {
						assert.ErrorIs(t, err, context.Canceled)
					}
				})
			}
		}
	}
}

// A send that finds the server's output already ended, and its context
// ended too, finds both ready, and the first check may take either: a
// request or a notification then fails with ErrTransportClosed and the end
// of its context; one whose context lives with ErrTransportClosed alone. The
// ended context here never fires Done, so the check takes the ended output.
func TestStdio_ACancelledSendAfterTheServerEndedFailsWithTheCancel(t *testing.T) {
	sends := []struct {
		name string
		send func(ctx context.Context, c *Stdio) error
	}{
		{"request", func(ctx context.Context, c *Stdio) error {
			response, err := c.SendRequest(ctx, request7)
			assert.Nil(t, response)
			return err
		}},
		{"notification", func(ctx context.Context, c *Stdio) error {
			return c.SendNotification(ctx, mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Method: "notifications/initialized"})
		}},
	}
	for _, s := range sends {
		for _, tc := range []struct {
			name      string
			cancelled bool
			want      string
		}{
			{"cancelled", true, "transport closed: context canceled"},
			{"live", false, "transport closed"},
		} {
			t.Run(s.name+", "+tc.name, func(t *testing.T) {
				clientIn, serverOut := io.Pipe()
				c := NewIO(clientIn, nopWriteCloser{io.Discard}, io.NopCloser(strings.NewReader("")))
				require.NoError(t, c.Start(t.Context()))
				t.Cleanup(func() { _ = c.Close() })
				_ = serverOut.Close()
				awaitDone(t, c)

				ctx := t.Context()
				if tc.cancelled {
					ctx = endedWithoutDone(t.Context())
				}
				err := s.send(ctx, c)
				require.EqualError(t, err, tc.want)
				assert.ErrorIs(t, err, ErrTransportClosed)
				if tc.cancelled {
					assert.ErrorIs(t, err, context.Canceled)
				}
			})
		}
	}
}
