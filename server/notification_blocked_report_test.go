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
	"sync"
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

// blockedReportServer is a server whose error hook holds every report until
// release is called, with a session "a" whose channel is full, so that every
// notification sent to it is reported blocked.
func blockedReportServer(t *testing.T) (s *MCPServer, release func(), reports chan blockedReport) {
	t.Helper()
	hold := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	reports = make(chan blockedReport, 1000)
	hooks := &Hooks{}
	hooks.AddOnError(func(_ context.Context, _ any, _ mcp.MCPMethod, message any, err error) {
		params, _ := message.(map[string]any)
		reports <- blockedReport{params: params, err: err}
		<-hold
	})
	s = NewMCPServer("test", "1.0.0", WithHooks(hooks))
	session := fakeSession{sessionID: "a", notificationChannel: make(chan mcp.JSONRPCNotification, 1), initialized: true}
	session.notificationChannel <- mcp.JSONRPCNotification{}
	require.NoError(t, s.RegisterSession(t.Context(), session))
	return s, release, reports
}

// blockedReport is one call of the error hook about a blocked notification.
type blockedReport struct {
	params map[string]any
	err    error
}

// waitForReports waits until n reports arrived on reports, then for a little
// longer, and returns every report that arrived.
func waitForReports(t *testing.T, reports chan blockedReport, n int) []blockedReport {
	t.Helper()
	var got []blockedReport
	deadline := time.After(10 * time.Second)
	for len(got) < n {
		select {
		case report := <-reports:
			got = append(got, report)
		case <-deadline:
			t.Fatalf("waited for %d reports of blocked notifications, %d arrived", n, len(got))
		}
	}
	settle := time.After(100 * time.Millisecond)
	for {
		select {
		case report := <-reports:
			got = append(got, report)
		case <-settle:
			return got
		}
	}
}

// Given an error hook that does not return, when notification after
// notification finds a session's channel full, then 16 reports run at once,
// not one more: the bound is pinned by its value.
func TestBlockedNotificationReportsRunSixteenAtOnce(t *testing.T) {
	s, _, reports := blockedReportServer(t)
	for range 100 {
		assert.ErrorIs(t, s.SendNotificationToSpecificClient("a", "notifications/message", nil), ErrNotificationChannelBlocked)
	}
	assert.Len(t, waitForReports(t, reports, 16), 16, "error hook calls running at once")
}

// A report past the bound is dropped, but not without a trace: the next
// report admitted counts the reports dropped before it, in its params under
// "droppedReports" and in its error text, so a broadcast whose copies were
// lost past the bound still says how many.
func TestBlockedNotificationReportsDroppedAreCounted(t *testing.T) {
	s, release, reports := blockedReportServer(t)
	for range 100 {
		_ = s.SendNotificationToSpecificClient("a", "notifications/message", nil)
	}
	for _, report := range waitForReports(t, reports, 16) {
		assert.NotContains(t, report.params, "droppedReports", "a report admitted before any was dropped")
	}
	release()
	require.Eventually(t, func() bool { return len(s.blockedReports) == 0 }, 10*time.Second, time.Millisecond,
		"the held reports returned their slots")

	s.SendNotificationToAllClients("notifications/message", nil)
	next := waitForReports(t, reports, 1)
	require.Len(t, next, 1)
	assert.Equal(t, int64(84), next[0].params["droppedReports"], "the reports dropped before this one")
	assert.ErrorIs(t, next[0].err, ErrNotificationChannelBlocked)
	assert.ErrorContains(t, next[0].err, "84 earlier reports dropped")

	_ = s.SendNotificationToSpecificClient("a", "notifications/message", nil)
	after := waitForReports(t, reports, 1)
	require.Len(t, after, 1)
	assert.NotContains(t, after[0].params, "droppedReports", "the count was carried once")
}
