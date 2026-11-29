package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// expiredTaskServer is a server with no options but tasks, and expire, which
// creates, ends and expires a task under id.
func expiredTaskServer(t *testing.T) (*MCPServer, func(id string)) {
	s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
	return s, func(id string) {
		t.Helper()
		entry, err := s.createTask(t.Context(), id, "tool", nil, nil)
		require.NoError(t, err)
		s.completeTask(entry, mcp.NewToolResultText("ok"), nil)
		s.expireTask(id, entry)
	}
}

// postLegacyRequestRaw posts body to url as a 2025-11-25 request with no session and
// returns the answer's status and body as they came.
func postLegacyRequestRaw(t *testing.T, url, body string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", mcp.ProtocolVersion20251125)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return fmt.Sprintf("%d %s", resp.StatusCode, strings.TrimSpace(string(raw)))
}

// tombstones is how many expired task IDs s remembers.
func tombstones(s *MCPServer) int {
	s.tasksMu.RLock()
	defer s.tasksMu.RUnlock()
	return len(s.expiredTasks)
}

// A server remembers at most as many expired task IDs as it keeps ended
// tasks, the oldest forgotten first: past the bound, the task that expired
// first answers as a task never known, and the others still as expired. An
// ID that expires again is remembered once.
func TestTaskStore_KeepsAtMostTheBoundOfTombstones(t *testing.T) {
	const bound = defaultMemoryTasksMaxEnded
	t.Run("the oldest goes", func(t *testing.T) {
		s, expire := expiredTaskServer(t)
		ctx := t.Context()
		for i := range bound {
			expire(fmt.Sprintf("expired %d", i))
		}
		_, _, err := s.getTask(ctx, "expired 0")
		require.EqualError(t, err, "task has expired", "with %d tombstones", bound)

		expire(fmt.Sprintf("expired %d", bound))
		assert.Equal(t, bound, tombstones(s), "after %d tasks expired", bound+1)
		_, _, err = s.getTask(ctx, "expired 0")
		assert.EqualError(t, err, "task not found", "the oldest tombstone, past the bound")
		_, _, err = s.getTask(ctx, "expired 1")
		assert.EqualError(t, err, "task has expired")
		_, _, err = s.getTask(ctx, fmt.Sprintf("expired %d", bound))
		assert.EqualError(t, err, "task has expired")
	})
	t.Run("an ID expired twice counts once", func(t *testing.T) {
		s, expire := expiredTaskServer(t)
		ctx := t.Context()
		expire("again")
		for i := range bound - 1 {
			expire(fmt.Sprintf("expired %d", i))
		}
		expire("again")
		assert.Equal(t, bound, tombstones(s))
		_, _, err := s.getTask(ctx, "again")
		assert.EqualError(t, err, "task has expired", "the ID expired last")
		_, _, err = s.getTask(ctx, "expired 0")
		assert.EqualError(t, err, "task has expired", "with %d tombstones", bound)
	})
}

// A tombstone dropped for the bound stops its timer, which holds it until
// the tombstone's time passes; the ones kept are the ones counted.
func TestTaskStore_ADroppedTombstoneStopsItsTimer(t *testing.T) {
	const bound = defaultMemoryTasksMaxEnded
	s, expire := expiredTaskServer(t)
	expire("expired 0")
	s.tasksMu.RLock()
	first := s.expiredTasks["expired 0"]
	s.tasksMu.RUnlock()
	require.NotNil(t, first, "the first task's tombstone")
	for i := 1; i <= bound; i++ {
		expire(fmt.Sprintf("expired %d", i))
	}
	s.tasksMu.RLock()
	_, kept := s.expiredTasks["expired 0"]
	counted := s.tombstones.Len()
	s.tasksMu.RUnlock()
	require.False(t, kept, "the oldest tombstone is dropped")
	assert.False(t, first.timer.Stop(), "the dropped tombstone's timer was still running")
	assert.Equal(t, bound, counted, "tombstones counted")
}

// One client with no session asking a 1 ms TTL leaves no more expired IDs
// behind than the bound, however many calls it makes, and a poll for a
// task whose tombstone went answers that the task is not found.
func TestTaskStore_KeepsAtMostTheBoundOfTombstonesOverHTTP(t *testing.T) {
	const bound = defaultMemoryTasksMaxEnded
	const calls, workers = 3000, 8
	s := boundedTaskServer()
	srv := httptest.NewServer(NewStreamableHTTPServer(s))
	defer srv.Close()
	// One idle connection kept per worker, so the workers reuse theirs rather
	// than open hundreds and leave their ports waiting to close.
	client := srv.Client()
	client.Transport.(*http.Transport).MaxIdleConnsPerHost = workers
	// call runs on the workers too, so it returns what went wrong rather than
	// failing the test.
	call := func(id int) (string, error) {
		message, err := tryLegacyCall(t.Context(), client, srv.URL, id, `{"name":"quick","arguments":{"n":"1"},"task":{"ttl":1}}`)
		if err != nil {
			return "", fmt.Errorf("call %d: %w", id, err)
		}
		result, _ := message["result"].(map[string]any)
		task, _ := result["task"].(map[string]any)
		taskID, _ := task["taskId"].(string)
		if taskID == "" {
			return "", fmt.Errorf("call %d: no task in %v", id, message)
		}
		return taskID, nil
	}
	allExpired := func() bool { kept, _ := storedTasks(s); return kept == 0 }
	first, err := call(1)
	require.NoError(t, err)
	require.Eventually(t, allExpired, 10*time.Second, time.Millisecond)
	getFirst := fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"tasks/get","params":{"taskId":%q}}`, first)
	assert.Equal(t, `200 {"jsonrpc":"2.0","id":7,"error":{"code":-32602,"message":"task has expired"}}`, postLegacyRequestRaw(t, srv.URL, getFirst))

	var wg sync.WaitGroup
	failed := make([]error, workers)
	for w := range workers {
		wg.Go(func() {
			for i := range calls / workers {
				if _, err := call(2 + w*calls + i); err != nil {
					failed[w] = err
					return
				}
			}
		})
	}
	wg.Wait()
	require.NoError(t, errors.Join(failed...), "the workers' calls")
	require.Eventually(t, allExpired, 10*time.Second, 5*time.Millisecond)
	assert.Equal(t, bound, tombstones(s), "after %d calls asking a 1 ms TTL", calls+1)
	assert.Equal(t, `200 {"jsonrpc":"2.0","id":7,"error":{"code":-32602,"message":"task not found"}}`, postLegacyRequestRaw(t, srv.URL, getFirst),
		"tasks/get for the task that expired first, past the bound")
}
