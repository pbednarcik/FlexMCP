package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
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
	message, err := tryLegacyCall(t.Context(), client, url, id, params)
	require.NoError(t, err)
	return message
}

// tryLegacyCall is postLegacyCall for a goroutine other than the test's,
// which must not fail the test: it returns what went wrong instead.
func tryLegacyCall(ctx context.Context, client *http.Client, url string, id int, params string) (map[string]any, error) {
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":%s}`, id, params)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", mcp.ProtocolVersion20251125)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var message map[string]any
	if err := json.Unmarshal(raw, &message); err != nil {
		return nil, fmt.Errorf("%w: %s", err, raw)
	}
	return message, nil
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

// A task that expired while working, then ended, is not counted against the
// bound: it is no longer kept, and does not push out a task that is.
func TestTaskStore_ATaskExpiredWhileWorkingIsNotCounted(t *testing.T) {
	const bound = defaultMemoryTasksMaxEnded
	s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
	ctx := t.Context()
	for i := range bound {
		entry, err := s.createTask(ctx, fmt.Sprintf("ended %d", i), "tool", nil, nil)
		require.NoError(t, err)
		s.completeTask(entry, mcp.NewToolResultText("ok"), nil)
	}
	working, err := s.createTask(ctx, "expired while working", "tool", nil, nil)
	require.NoError(t, err)
	s.expireTask("expired while working", working)
	s.completeTask(working, mcp.NewToolResultText("ok"), nil)

	_, _, err = s.getTask(ctx, "ended 0")
	assert.NoError(t, err, "the first of the %d ended tasks kept", bound)
	s.tasksMu.RLock()
	counted := s.endedTasks.Len()
	s.tasksMu.RUnlock()
	assert.Equal(t, bound, counted, "ended tasks counted")
}

// A tasks/result blocked on a working task answers the task's result once
// it ends, though the tasks that end after it push it out of the store
// before the waiter runs: the waiter holds the task it found. Each run waits
// until the waiter is blocked on the task before ending it. On one P the
// waiter runs only once the others have ended; on every P, now and then.
func TestTaskStore_AWaitingResultKeepsItsTask(t *testing.T) {
	const bound = defaultMemoryTasksMaxEnded
	for _, tc := range []struct {
		name  string
		procs int
		runs  int
	}{
		{"one P", 1, 20},
		{"every P", runtime.GOMAXPROCS(0), 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(tc.procs))
			lost := 0
			for range tc.runs {
				synctest.Test(t, func(t *testing.T) {
					s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithMaxConcurrentTasks(0))
					ctx := t.Context()
					target, err := s.createTask(ctx, "target", "tool", nil, nil)
					require.NoError(t, err)
					others := make([]*taskEntry, bound)
					for i := range others {
						others[i], err = s.createTask(ctx, fmt.Sprintf("other %d", i), "tool", nil, nil)
						require.NoError(t, err)
					}
					answer := make(chan *requestError, 1)
					go func() {
						_, reqErr := s.handleTaskResult(ctx, 1, mcp.TaskResultRequest{Params: mcp.TaskResultParams{TaskId: "target"}})
						answer <- reqErr
					}()
					synctest.Wait() // the waiter is blocked on the working task
					s.completeTask(target, mcp.NewToolResultText("ok"), nil)
					for _, other := range others {
						s.completeTask(other, mcp.NewToolResultText("ok"), nil)
					}
					if reqErr := <-answer; reqErr != nil {
						lost++
					}
				})
			}
			assert.Zero(t, lost, "on %d P: of %d tasks/result waiting on a task that %d others pushed out as they ended, %d answered an error",
				tc.procs, tc.runs, bound, lost)
		})
	}
}

// A tasks/result blocked on a working task whose TTL passes meanwhile
// answers what tasks/get answers for the task: that it has expired, not its
// cancellation or a result.
func TestTaskStore_AWaitingResultAnswersItsTaskExpired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
		ctx := t.Context()
		entry, err := s.createTask(ctx, "expires", "tool", nil, nil)
		require.NoError(t, err)
		answer := make(chan *requestError, 1)
		go func() {
			_, reqErr := s.handleTaskResult(ctx, 1, mcp.TaskResultRequest{Params: mcp.TaskResultParams{TaskId: "expires"}})
			answer <- reqErr
		}()
		synctest.Wait() // the waiter is blocked on the working task
		s.expireTask("expires", entry)
		s.markTaskCancelled(ctx, entry) // its handler saw its context end
		reqErr := <-answer
		require.NotNil(t, reqErr, "tasks/result for a task that expired as it waited")
		assert.Equal(t, mcp.INVALID_PARAMS, reqErr.code)
		assert.EqualError(t, reqErr.err, "task has expired")
		_, _, err = s.getTask(ctx, "expires")
		assert.EqualError(t, err, "task has expired", "tasks/get")
	})
}
