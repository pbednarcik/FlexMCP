package transport

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/pbednarcik/flexmcp/server"
)

// L3: over the in-process transport, a subscriptions/listen reusing the id
// of a cancelled one (BaseProtocol.md row 4) receives every tool list change
// that follows, and the cancelled listen sends nothing after its cancel
// (Transports.md row 6): whether the first was cancelled before its handler
// acted, or once it was acknowledged. Each round waits for the cancelled
// listen's call to return before it changes the tool list, so what the reuse
// misses is missed for good.
func TestInProcessListenReusingACancelledListensIDReceivesEveryChange(t *testing.T) {
	t.Run("the first cancelled before its handler acts", func(t *testing.T) {
		held, release := make(chan struct{}), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		var mu sync.Mutex
		holding := false
		hooks := &server.Hooks{}
		hooks.AddOnRequestInitialization(func(_ context.Context, id any, _ any) error {
			mu.Lock()
			first := fmt.Sprint(id) == "L" && !holding
			holding = holding || first
			mu.Unlock()
			if first {
				close(held)
				<-release
			}
			return nil
		})
		c := newListenReuseClient(t, server.WithHooks(hooks))

		// Given the first listen on "L", filed and held before its handler acts
		first := c.listen(t, "L")
		select {
		case <-held:
		case <-time.After(3 * time.Second):
			t.Fatal("the first listen never reached its request hook")
		}
		// When it is cancelled and a listen reuses "L", which is
		// acknowledged, and then the first goes on and returns
		c.cancel(t, "L")
		reuse := c.listen(t, "L")
		c.awaitAcks(t, "L", 1)
		releaseOnce()
		awaitReturned(t, first, "the cancelled first listen")
		// Then the reuse receives every change
		c.expectReceives(t, "L", reuse)
		// And the first, cancelled before its handler ran, was never
		// acknowledged
		if acks := c.acks("L"); acks != 1 {
			t.Errorf("%d acknowledgements tagged \"L\", want 1, the reuse's: the listen cancelled before its handler ran was acknowledged after its cancel", acks)
		}
	})

	t.Run("the first cancelled once acknowledged, n=20", func(t *testing.T) {
		c := newListenReuseClient(t)
		for i := range 20 {
			id := fmt.Sprintf("E%d", i)
			// Given a listen acknowledged on id
			first := c.listen(t, id)
			c.awaitAcks(t, id, 1)
			// When it is cancelled, a listen reuses id, and the first returns
			c.cancel(t, id)
			reuse := c.listen(t, id)
			c.awaitAcks(t, id, 2)
			awaitReturned(t, first, fmt.Sprintf("round %d: the cancelled first listen", i))
			// Then the reuse receives every change
			c.expectReceives(t, id, reuse)
			// And two acknowledgements went out: the first's, before its
			// cancel, and the reuse's
			if acks := c.acks(id); acks != 2 {
				t.Fatalf("round %d: %d acknowledgements tagged %q, want 2", i, acks, id)
			}
			c.cancel(t, id)
			awaitReturned(t, reuse, fmt.Sprintf("round %d: the cancelled reuse", i))
		}
	})
}

// listenReuseClient is an in-process transport to a server with tool list
// changes; it records every notification the server sends it.
type listenReuseClient struct {
	server *server.MCPServer
	tr     *InProcessTransport
	mu     sync.Mutex
	notes  []mcp.JSONRPCNotification
	added  chan struct{} // a notification was recorded
	tools  int
}

func newListenReuseClient(t *testing.T, opts ...server.ServerOption) *listenReuseClient {
	t.Helper()
	c := &listenReuseClient{added: make(chan struct{}, 1)}
	c.server = server.NewMCPServer("test", "1.0.0", append([]server.ServerOption{server.WithToolCapabilities(true)}, opts...)...)
	c.tr = NewInProcessTransport(c.server)
	c.tr.SetNotificationHandler(func(n mcp.JSONRPCNotification) {
		c.mu.Lock()
		c.notes = append(c.notes, n)
		c.mu.Unlock()
		select {
		case c.added <- struct{}{}:
		default:
		}
	})
	if err := c.tr.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.tr.Close() })
	return c
}

// listen sends a subscriptions/listen on id from its own goroutine and
// returns the channel its answer lands on once the call returns.
func (c *listenReuseClient) listen(t *testing.T, id string) <-chan *JSONRPCResponse {
	returned := make(chan *JSONRPCResponse, 1)
	ctx := t.Context()
	go func() {
		response, _ := c.tr.SendRequest(ctx, JSONRPCRequest{
			JSONRPC: mcp.JSONRPC_VERSION,
			ID:      mcp.NewRequestId(id),
			Method:  string(mcp.MethodSubscriptionsListen),
			Params: map[string]any{
				"notifications": map[string]any{"toolsListChanged": true},
				"_meta": map[string]any{
					"io.modelcontextprotocol/protocolVersion":    mcp.ProtocolVersion20260728,
					"io.modelcontextprotocol/clientCapabilities": map[string]any{},
				},
			},
		})
		returned <- response
	}()
	return returned
}

// cancel sends notifications/cancelled naming id; the server takes it before
// the call returns.
func (c *listenReuseClient) cancel(t *testing.T, id string) {
	t.Helper()
	if err := c.tr.SendNotification(t.Context(), mcp.JSONRPCNotification{
		JSONRPC: mcp.JSONRPC_VERSION,
		Method:  string(mcp.MethodNotificationCancelled),
		Params:  mcp.NotificationParams{AdditionalFields: map[string]any{"requestId": id}},
	}); err != nil {
		t.Fatal(err)
	}
}

// count counts the notifications of method tagged with the subscription id.
func (c *listenReuseClient) count(method mcp.MCPMethod, id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, note := range c.notes {
		if note.Method == string(method) && fmt.Sprint(note.Params.Meta[mcp.MetaKeySubscriptionID]) == id {
			n++
		}
	}
	return n
}

func (c *listenReuseClient) acks(id string) int {
	return c.count(mcp.MethodNotificationSubscriptionsAcknowledged, id)
}

// awaitCount waits until n notifications of method tagged id were received.
func (c *listenReuseClient) awaitCount(t *testing.T, method mcp.MCPMethod, id string, n int, describe string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for c.count(method, id) < n {
		select {
		case <-c.added:
		case <-deadline:
			t.Fatalf("%s: %d %s tagged %q within 3s, want %d (acknowledgements %d)", describe, c.count(method, id), method, id, n, c.acks(id))
		}
	}
}

func (c *listenReuseClient) awaitAcks(t *testing.T, id string, n int) {
	t.Helper()
	c.awaitCount(t, mcp.MethodNotificationSubscriptionsAcknowledged, id, n, "the acknowledgement")
}

// expectReceives fails the test unless each of three tool list changes
// reaches the listen on id, and the reuse's call has not returned (it was
// not refused).
func (c *listenReuseClient) expectReceives(t *testing.T, id string, reuse <-chan *JSONRPCResponse) {
	t.Helper()
	for change := 1; change <= 3; change++ {
		want := c.count(mcp.MethodNotificationToolsListChanged, id) + 1
		c.tools++
		c.server.AddTool(mcp.NewTool(fmt.Sprintf("lr-tool-%d", c.tools)), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})
		c.awaitCount(t, mcp.MethodNotificationToolsListChanged, id, want, fmt.Sprintf("tool list change %d of 3 after the cancelled listen on %q returned", change, id))
	}
	select {
	case response := <-reuse:
		t.Fatalf("the listen reusing %q returned before its cancel: %+v", id, response)
	default:
	}
}

// awaitReturned waits for a listen's call to return.
func awaitReturned(t *testing.T, returned <-chan *JSONRPCResponse, describe string) {
	t.Helper()
	select {
	case <-returned:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s did not return within 3s", describe)
	}
}
