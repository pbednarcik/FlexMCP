package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openStalledListen opens a subscriptions/listen stream on a connection of
// its own, reads its acknowledgement, and reads nothing more.
func openStalledListen(t *testing.T, addr string, id int) {
	t.Helper()
	meta, err := json.Marshal(modernMeta())
	require.NoError(t, err)
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},"_meta":%s}}`, id, meta)
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nAccept: application/json, text/event-stream\r\n"+
		"Mcp-Protocol-Version: %s\r\nMcp-Method: %s\r\nContent-Length: %d\r\n\r\n%s",
		addr, mcp.ProtocolVersion20260728, mcp.MethodSubscriptionsListen, len(body), body)
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadString('\n')
		require.NoError(t, err)
		if strings.Contains(line, mcp.MethodNotificationSubscriptionsAcknowledged) {
			return
		}
	}
}

// Given listen clients that stopped reading and an error hook that takes its
// time, as one reporting to a remote sink does, when the server broadcasts,
// then the reports of the copies that found a channel full do not start a
// goroutine each: at most maxBlockedReports run at once, however many
// broadcasts find however many streams stalled.
func TestBlockedNotificationReportsAreBounded(t *testing.T) {
	hooks := &Hooks{}
	hooks.AddOnError(func(context.Context, any, mcp.MCPMethod, any, error) { time.Sleep(50 * time.Millisecond) })
	mcpServer := NewMCPServer("test", "1.0.0", WithToolCapabilities(true), WithHooks(hooks))
	srv := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	// Registered before the streams, so their connections close first and
	// Close does not wait out the write timeout of the stalled requests.
	t.Cleanup(srv.Close)
	const stalled, broadcasts = 50, 400
	for i := range stalled {
		openStalledListen(t, srv.Listener.Addr().String(), i+1)
	}
	open := runtime.NumGoroutine()
	pad := map[string]any{"pad": strings.Repeat("x", 64<<10)}
	peak := open
	for range broadcasts {
		mcpServer.SendNotificationToAllClients(mcp.MethodNotificationToolsListChanged, pad)
		peak = max(peak, runtime.NumGoroutine())
	}
	assert.LessOrEqual(t, peak-open, stalled,
		"given %d stalled listen streams and a 50ms error hook, after %d broadcasts: want at most %d goroutines more than with the streams open (%d), got %d more",
		stalled, broadcasts, stalled, open, peak-open)
}
