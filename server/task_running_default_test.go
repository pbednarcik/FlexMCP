package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// workingTaskServer serves 2025-11-25 tasks of one tool, slow, whose
// handler works until release is closed or its context ends.
func workingTaskServer(release chan struct{}, opts ...ServerOption) *MCPServer {
	s := NewMCPServer("test", "1.0.0", append([]ServerOption{WithToolCapabilities(true), WithTaskCapabilities(true, true, true)}, opts...)...)
	s.AddTool(mcp.NewTool("slow", mcp.WithTaskSupport(mcp.TaskSupportOptional)),
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return mcp.NewToolResultText("ok"), nil
		})
	return s
}

// postLegacyCallRaw posts a 2025-11-25 tools/call with no session and
// returns the answer's status and body as they came.
func postLegacyCallRaw(t *testing.T, client *http.Client, url string, id int, params string) string {
	t.Helper()
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":%s}`, id, params)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", mcp.ProtocolVersion20251125)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return fmt.Sprintf("%d %s", resp.StatusCode, strings.TrimSpace(string(raw)))
}

// releaseWorkingTasks lets s's slow tasks end and waits until none runs.
func releaseWorkingTasks(t *testing.T, s *MCPServer, release chan struct{}) {
	t.Helper()
	close(release)
	require.Eventually(t, func() bool { _, running := storedTasks(s); return running == 0 }, 10*time.Second, 10*time.Millisecond)
}

// Without WithMaxConcurrentTasks, a server runs at most MemoryTasks' default
// of tasks at once, and refuses the call past it as the option set to that
// number refuses it: the same error, the same bytes on the wire.
func TestTaskStore_RefusesTheCallPastTheDefaultRunningLimit(t *testing.T) {
	const limit = defaultMemoryTasksMaxRunning
	const want = `200 {"jsonrpc":"2.0","id":101,"error":{"code":-32603,"message":"max concurrent tasks limit reached (100)"}}`
	for _, tc := range []struct {
		name string
		opts []ServerOption
	}{
		{"no options", nil},
		{"WithMaxConcurrentTasks(100)", []ServerOption{WithMaxConcurrentTasks(limit)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			s := workingTaskServer(release, tc.opts...)
			srv := httptest.NewServer(NewStreamableHTTPServer(s))
			defer srv.Close()
			defer releaseWorkingTasks(t, s, release)
			for i := range limit {
				message := postLegacyCall(t, srv.Client(), srv.URL, i+1, `{"name":"slow","arguments":{},"task":{}}`)
				require.NotNil(t, message["result"], "call %d of %d: %v", i+1, limit, message)
			}
			assert.Equal(t, want, postLegacyCallRaw(t, srv.Client(), srv.URL, limit+1, `{"name":"slow","arguments":{},"task":{}}`),
				"given %s, the call past %d working tasks", tc.name, limit)
		})
	}
}

// One client with no session, calling a tool that stays working, holds no
// more of a server's tasks, and their goroutines, than the default running
// limit, however many calls it makes.
func TestTaskStore_KeepsAtMostTheDefaultOfWorkingTasks(t *testing.T) {
	const limit = defaultMemoryTasksMaxRunning
	const calls = 3000
	release := make(chan struct{})
	s := workingTaskServer(release)
	srv := httptest.NewServer(NewStreamableHTTPServer(s))
	defer srv.Close()
	defer releaseWorkingTasks(t, s, release)
	for i := range calls {
		postLegacyCall(t, srv.Client(), srv.URL, i+1, `{"name":"slow","arguments":{},"task":{}}`)
	}
	kept, running := storedTasks(s)
	assert.Equal(t, limit, running, "after %d calls to a tool that stays working: want %d running, got %d", calls, limit, running)
	assert.Equal(t, limit, kept, "after %d calls to a tool that stays working: want %d kept, got %d", calls, limit, kept)
}
