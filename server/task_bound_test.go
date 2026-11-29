package server

import (
	"context"
	"encoding/json"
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

// boundedTaskServer serves 2025-11-25 tasks of one tool, quick, whose
// handler returns at once and whose argument n is required.
func boundedTaskServer(opts ...ServerOption) *MCPServer {
	s := NewMCPServer("test", "1.0.0", append([]ServerOption{WithToolCapabilities(true), WithTaskCapabilities(true, true, true)}, opts...)...)
	s.AddTool(mcp.NewTool("quick", mcp.WithTaskSupport(mcp.TaskSupportOptional), mcp.WithString("n", mcp.Required())),
		func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok " + request.GetString("n", "")), nil
		})
	return s
}

// postLegacyCall posts a 2025-11-25 tools/call with no session and returns
// the decoded answer.
func postLegacyCall(t *testing.T, client *http.Client, url string, id int, params string) map[string]any {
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
	var message map[string]any
	require.NoError(t, json.Unmarshal(raw, &message), "%s", raw)
	return message
}

// storedTasks is how many tasks s keeps, and how many of them run.
func storedTasks(s *MCPServer) (kept, running int) {
	s.tasksMu.RLock()
	defer s.tasksMu.RUnlock()
	return len(s.tasks), s.activeTasks
}

// A server keeps at most MemoryTasks' bound of ended 2025-11-25 tasks, so
// one client with no session, as every client over Streamable HTTP is, holds
// no more of its memory than that by calling more: whatever the TTL and the
// concurrency limit, and whether the call's arguments were valid.
func TestTaskStore_KeepsAtMostTheBoundOfEndedTasks(t *testing.T) {
	const bound = defaultMemoryTasksMaxEnded
	const calls = bound + 500
	for _, tc := range []struct {
		name      string
		opts      []ServerOption
		arguments string
	}{
		{"no options", nil, `{"n":"1"}`},
		{"valid calls, ttl 1h, 10 running", []ServerOption{WithTaskTTL(time.Hour), WithMaxConcurrentTasks(10)}, `{"n":"1"}`},
		{"invalid arguments, ttl 1h, 1 running, validation on", []ServerOption{WithTaskTTL(time.Hour), WithMaxConcurrentTasks(1), WithInputSchemaValidation()}, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := boundedTaskServer(tc.opts...)
			srv := httptest.NewServer(NewStreamableHTTPServer(s))
			defer srv.Close()
			created := 0
			for i := range calls {
				message := postLegacyCall(t, srv.Client(), srv.URL, i+1, fmt.Sprintf(`{"name":"quick","arguments":%s,"task":{}}`, tc.arguments))
				if result, ok := message["result"].(map[string]any); ok && result["task"] != nil {
					created++
				}
			}
			require.Greater(t, created, bound, "tasks created")
			require.Eventually(t, func() bool { _, running := storedTasks(s); return running == 0 }, 10*time.Second, 10*time.Millisecond)
			kept, _ := storedTasks(s)
			assert.Equal(t, bound, kept, "given %s, after %d task-augmented calls (%d answered with a task): want %d tasks kept, got %d",
				tc.name, calls, created, bound, kept)
		})
	}
}

// The task that ended first goes first, as in MemoryTasks: a task still
// working is never dropped however long ago it was created, a task that
// ended late is kept over ones created after it that ended before it, and a
// task cancelled, by tasks/cancel or as its handler saw its context end, has
// ended and counts. A dropped task is not found, not expired.
func TestTaskStore_DropsTheTaskThatEndedFirst(t *testing.T) {
	const bound = defaultMemoryTasksMaxEnded
	s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
	ctx := t.Context()
	create := func(id string) *taskEntry {
		t.Helper()
		entry, err := s.createTask(ctx, id, "tool", nil, nil)
		require.NoError(t, err)
		return entry
	}
	kept := func(id string) bool {
		_, _, err := s.getTask(ctx, id)
		return err == nil
	}

	create("working")
	late := create("ended late")
	handlerSawItsEnd := create("cancelled by its handler")
	for i := range bound {
		s.completeTask(create(fmt.Sprintf("ended %d", i)), mcp.NewToolResultText("ok"), nil)
	}
	require.True(t, kept("ended 0"), "the bound is kept whole")

	s.completeTask(late, mcp.NewToolResultText("ok"), nil)
	assert.False(t, kept("ended 0"), "the task that ended first is dropped")
	assert.True(t, kept("ended 1"))
	assert.True(t, kept("ended late"), "a task that ended last is kept")
	assert.True(t, kept("working"), "a working task is not dropped")

	require.NoError(t, s.cancelTask(ctx, "working"))
	assert.False(t, kept("ended 1"), "a task cancelled by tasks/cancel has ended")
	assert.True(t, kept("working"))

	s.markTaskCancelled(ctx, handlerSawItsEnd)
	assert.False(t, kept("ended 2"), "a task cancelled as its handler saw its context end has ended")
	assert.True(t, kept("cancelled by its handler"))

	all, _ := storedTasks(s)
	assert.Equal(t, bound, all)
	_, _, err := s.getTask(ctx, "ended 0")
	assert.EqualError(t, err, "task not found")
}

// A task that expired is no longer counted against the bound: the bound
// counts the ended tasks kept.
func TestTaskStore_AnExpiredTaskLeavesTheCount(t *testing.T) {
	const bound = defaultMemoryTasksMaxEnded
	s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
	ctx := t.Context()
	complete := func(id string) *taskEntry {
		t.Helper()
		entry, err := s.createTask(ctx, id, "tool", nil, nil)
		require.NoError(t, err)
		s.completeTask(entry, mcp.NewToolResultText("ok"), nil)
		return entry
	}

	complete("ended 0")
	s.expireTask("expired", complete("expired"))
	for i := 1; i < bound; i++ {
		complete(fmt.Sprintf("ended %d", i))
	}
	_, _, err := s.getTask(ctx, "ended 0")
	require.NoError(t, err, "with %d ended tasks kept, the first of them is kept too", bound)
	complete(fmt.Sprintf("ended %d", bound))
	_, _, err = s.getTask(ctx, "ended 0")
	assert.EqualError(t, err, "task not found", "with %d ended tasks kept", bound+1)
}

// A task dropped for the bound stops its TTL's timer, which holds the task,
// its result with it, until the TTL passes.
func TestTaskStore_ADroppedTaskStopsItsTimer(t *testing.T) {
	const bound = defaultMemoryTasksMaxEnded
	s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithTaskTTL(time.Hour))
	ctx := t.Context()
	var first *taskEntry
	for i := range bound + 1 {
		entry, err := s.createTask(ctx, fmt.Sprintf("ended %d", i), "tool", nil, nil)
		require.NoError(t, err)
		s.completeTask(entry, mcp.NewToolResultText("ok"), nil)
		if i == 0 {
			first = entry
		}
	}
	s.tasksMu.RLock()
	_, kept := s.tasks["ended 0"]
	timer := first.expiry
	s.tasksMu.RUnlock()
	require.False(t, kept, "the task that ended first is dropped")
	require.NotNil(t, timer, "the task's TTL timer")
	assert.False(t, timer.Stop(), "the dropped task's timer was still running")
}
