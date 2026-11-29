package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// On stdio, a cancellation whose member names only fold onto the defined
// ones is refused as the core refuses it: it cancels nothing, and the request
// is answered. One spelled as defined cancels it.
func TestStdioCancelsOnlyOnACancellationSpelledAsDefined(t *testing.T) {
	for line, cancels := range map[string]bool{
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`:               true,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"RequestId":7}}`:               false,
		`{"jsonrpc":"2.0","Method":"notifications/cancelled","params":{"requestId":7}}`:               false,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7,"requestId":7}}`: false,
	} {
		t.Run(line, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			handlerErr := make(chan error, 1)
			srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false))
			srv.AddTool(mcp.NewTool("slow"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				close(started)
				select {
				case <-ctx.Done():
				case <-release:
				}
				handlerErr <- ctx.Err()
				return mcp.NewToolResultText("done"), nil
			})
			send, out := stdioPipes(t, srv)
			send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"slow"}}`)
			<-started
			send(line)
			// A cancellation reaches the handler at once; give a refused one
			// the time it would take, then let the handler finish.
			var err error
			select {
			case err = <-handlerErr:
			case <-time.After(200 * time.Millisecond):
				close(release)
				err = <-handlerErr
			}
			send(`{"jsonrpc":"2.0","id":8,"method":"ping"}`)
			// Nothing orders the answers to 7 and 8: a request that goes on is
			// waited for itself; a cancelled one has had until the ping's answer.
			answered7 := false
			for answered8 := false; !answered8 || (!cancels && !answered7); {
				select {
				case msg := <-out:
					switch msg["id"] {
					case float64(7):
						if answered7 {
							t.Fatalf("7 was answered twice before the ping's answer (cancelled: %v); want one answer at most", cancels)
						}
						answered7 = true
					case float64(8):
						answered8 = true
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("answered 7: %v, the ping: %v; want the ping's answer, and 7's unless it was cancelled", answered7, answered8)
				}
			}
			// The ping shows no answer to 7, nor a second one, written before
			// its own, not one written after; a second ping shows none written
			// between the two answers, not one written later.
			send(`{"jsonrpc":"2.0","id":9,"method":"ping"}`)
			for answered9 := false; !answered9; {
				select {
				case msg := <-out:
					switch msg["id"] {
					case float64(7):
						t.Fatalf("7 was answered after the ping's answer (cancelled: %v); want no answer to it then", cancels)
					case float64(9):
						answered9 = true
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the second ping was not answered")
				}
			}
			if cancels {
				require.ErrorIs(t, err, context.Canceled)
				assert.False(t, answered7, "a cancelled request is not answered")
			} else {
				require.NoError(t, err, "a refused cancellation cancels nothing")
				assert.True(t, answered7, "the request goes on and is answered")
			}
		})
	}
}
