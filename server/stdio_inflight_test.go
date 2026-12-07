package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// stdioReadLoop is a stdio server whose read loop the test drives itself, one
// processMessage per line, with a tool call queue of the given size and no
// worker on it until the test runs one: what the loop has done by the time it
// takes the next line is then there to see.
func stdioReadLoop(t *testing.T, mcpServer *MCPServer, queueSize int) (*StdioServer, context.Context) {
	t.Helper()
	s := NewStdioServer(mcpServer)
	s.SetErrorLogger(log.New(io.Discard, "", 0))
	s.responses = make(chan stdioResponse, 1024)
	s.toolCallQueue = make(chan *toolCallWork, queueSize)
	t.Cleanup(s.requestWg.Wait)
	return s, mcpServer.WithContext(t.Context(), s.session)
}

// stdioFiled reports whether a request on id is filed for cancellation in the
// stdio session.
func stdioFiled(ctx context.Context, mcpServer *MCPServer, id int64) bool {
	key, _ := inflightKey(ctx, id)
	_, filed := mcpServer.inflightCancels.Load(key)
	return filed
}

// filedCount is the number of requests filed for cancellation.
func filedCount(mcpServer *MCPServer) (n int) {
	mcpServer.inflightCancels.Range(func(any, any) bool {
		n++
		return true
	})
	return n
}

// runQueuedCalls has one worker take every queued tool call, then end.
func runQueuedCalls(ctx context.Context, s *StdioServer) {
	close(s.toolCallQueue)
	s.workerWg.Add(1)
	s.toolCallWorker(ctx)
}

// queuedResponse is the next response queued for the writer.
func queuedResponse(t *testing.T, s *StdioServer) stdioLine {
	t.Helper()
	select {
	case response := <-s.responses:
		raw, err := json.Marshal(response.message)
		require.NoError(t, err)
		line := stdioLine{raw: string(raw)}
		require.NoError(t, json.Unmarshal(raw, &line))
		return line
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for a queued response")
		return stdioLine{}
	}
}

func pingLine(id int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, id)
}

// A tool call is filed for cancellation by the read loop, before the next
// line is read: a cancel that follows it at once ends the context the call
// will run under and frees the id, with the call still waiting in the queue.
func TestStdioFiling_AToolCallIsFiledWhenTheReadLoopQueuesIt(t *testing.T) {
	started := 0
	mcpServer := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	mcpServer.AddTool(mcp.NewTool("count"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		started++
		return mcp.NewToolResultText("ok"), nil
	})
	s, ctx := stdioReadLoop(t, mcpServer, 4)

	require.NoError(t, s.processMessage(ctx, []byte(toolCallLine(7, "count"))))
	require.True(t, stdioFiled(ctx, mcpServer, 7), "the queued call is not filed for cancellation when the read loop moves on")
	require.Len(t, s.toolCallQueue, 1)

	require.NoError(t, s.processMessage(ctx, []byte(cancelLine(7))))
	require.False(t, stdioFiled(ctx, mcpServer, 7), "the cancel left the call filed")
	work := <-s.toolCallQueue
	require.Error(t, work.ctx.Err(), "the cancel did not end the queued call's context")
	s.toolCallQueue <- work

	// The id is free: a request that reuses it is filed and answered.
	require.NoError(t, s.processMessage(ctx, []byte(pingLine(7))))
	answer := queuedResponse(t, s)
	require.Equal(t, "{}", string(answer.Result), "the reuse of a cancelled call's id: %s", answer.raw)

	runQueuedCalls(ctx, s)
	s.requestWg.Wait()
	require.Zero(t, started, "a call cancelled while queued was started")
	require.Zero(t, filedCount(mcpServer), "an entry was left behind")
}

// A request that is no tool call is filed by the read loop too, before its
// goroutine runs: request, cancel and a reuse of the id, one after the other
// with nothing between them, and every cancel finds its request, every reuse
// a free id.
func TestStdioFiling_ARequestIsFiledWhenTheReadLoopHandsItOver(t *testing.T) {
	// A handler waits for its cancel, however long the read loop takes to
	// read it; one whose cancel never reaches it is let go at the end.
	var cancelled, uncancelled atomic.Int64
	giveUp := make(chan struct{})
	mcpServer := NewMCPServer("test", "1.0.0", WithPromptCapabilities(true))
	mcpServer.AddPrompt(mcp.NewPrompt("wait"), func(ctx context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		select {
		case <-ctx.Done():
			cancelled.Add(1)
		case <-giveUp:
			uncancelled.Add(1)
		}
		return &mcp.GetPromptResult{Messages: []mcp.PromptMessage{}}, nil
	})
	s, ctx := stdioReadLoop(t, mcpServer, 1)
	t.Cleanup(sync.OnceFunc(func() { close(giveUp) }))

	const n = 200
	unfiled := 0
	for id := range n {
		require.NoError(t, s.processMessage(ctx, fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,"method":"prompts/get","params":{"name":"wait"}}`, id)))
		if !stdioFiled(ctx, mcpServer, int64(id)) {
			unfiled++
		}
		require.NoError(t, s.processMessage(ctx, []byte(cancelLine(id))))
		require.NoError(t, s.processMessage(ctx, []byte(pingLine(id))))
	}
	require.Zero(t, unfiled, "requests not filed for cancellation when the read loop moved on, of %d", n)
	require.Eventually(t, func() bool { return cancelled.Load() == n }, 10*time.Second, time.Millisecond,
		"cancelled requests whose handler saw no cancel, of %d", n)
	s.requestWg.Wait()
	require.Zero(t, uncancelled.Load(), "cancelled requests that ran uncancelled, of %d", n)
	pinged, refused := 0, 0
	for range len(s.responses) {
		switch line := queuedResponse(t, s); {
		case isInFlightRefusal(line):
			refused++
		case string(line.Result) == "{}":
			pinged++
		}
	}
	require.Zero(t, refused, "reuses of a cancelled id refused as in flight, of %d", n)
	require.Equal(t, n, pinged, "reuses answered")
	require.Zero(t, filedCount(mcpServer), "an entry was left behind")
}

// What the read loop filed is released when the call's handler returns,
// however it returns, before its response is queued.
func TestStdioFiling_AToolCallIsReleasedWhenItsHandlerReturns(t *testing.T) {
	var served context.Context
	mcpServer := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	mcpServer.AddTool(mcp.NewTool("answers"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		served = ctx
		return mcp.NewToolResultText("ok"), nil
	})
	mcpServer.AddTool(mcp.NewTool("fails"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, errors.New("failed")
	})
	mcpServer.AddTool(mcp.NewTool("panics"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		panic("boom")
	})
	for _, tool := range []string{"answers", "fails", "panics", "unknown"} {
		t.Run(tool, func(t *testing.T) {
			s, ctx := stdioReadLoop(t, mcpServer, 1)
			require.NoError(t, s.processMessage(ctx, []byte(toolCallLine(7, tool))))
			require.True(t, stdioFiled(ctx, mcpServer, 7), "the queued call is not filed")

			runQueuedCalls(ctx, s)
			require.False(t, stdioFiled(ctx, mcpServer, 7), "the call is still filed after its handler returned")
			require.Equal(t, "7", string(queuedResponse(t, s).ID))
			if tool == "answers" {
				require.Error(t, served.Err(), "the context of a call that returned was not ended")
			}
		})
	}
}

// The same for a request served on its own goroutine.
func TestStdioFiling_ARequestIsReleasedWhenItsHandlerReturns(t *testing.T) {
	var served context.Context
	mcpServer := NewMCPServer("test", "1.0.0", WithPromptCapabilities(true))
	mcpServer.AddPrompt(mcp.NewPrompt("answers"), func(ctx context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		served = ctx
		return &mcp.GetPromptResult{Messages: []mcp.PromptMessage{}}, nil
	})
	mcpServer.AddPrompt(mcp.NewPrompt("fails"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return nil, errors.New("failed")
	})
	mcpServer.AddPrompt(mcp.NewPrompt("panics"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		panic("boom")
	})
	lines := map[string]string{
		"answers":         `{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"answers"}}`,
		"fails":           `{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"fails"}}`,
		"panics":          `{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"panics"}}`,
		"refused version": `{"jsonrpc":"1.0","id":7,"method":"ping"}`,
	}
	for name, line := range lines {
		t.Run(name, func(t *testing.T) {
			s, ctx := stdioReadLoop(t, mcpServer, 1)
			require.NoError(t, s.processMessage(ctx, []byte(line)))
			// The response is queued after the release.
			require.Equal(t, "7", string(queuedResponse(t, s).ID))
			require.False(t, stdioFiled(ctx, mcpServer, 7), "the request is still filed after its handler returned")
			if name == "answers" {
				require.Error(t, served.Err(), "the context of a request that returned was not ended")
			}
		})
	}
}

// A cancelled request that returns after its id was taken again releases its
// own entry and no other: the request that reused the id stays filed, and a
// cancel still finds it.
func TestStdioFiling_AReleaseLeavesTheReuseOfItsIDFiled(t *testing.T) {
	started := make(chan struct{}, 2)
	hold := make(chan struct{})
	mcpServer := NewMCPServer("test", "1.0.0", WithPromptCapabilities(true))
	mcpServer.AddPrompt(mcp.NewPrompt("held"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		started <- struct{}{}
		<-hold
		return &mcp.GetPromptResult{Messages: []mcp.PromptMessage{}}, nil
	})
	mcpServer.AddPrompt(mcp.NewPrompt("wait"), func(ctx context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	s, ctx := stdioReadLoop(t, mcpServer, 1)
	await := func(what string) {
		t.Helper()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}

	require.NoError(t, s.processMessage(ctx, []byte(`{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"held"}}`)))
	await("the first request")
	require.NoError(t, s.processMessage(ctx, []byte(cancelLine(7))))
	require.NoError(t, s.processMessage(ctx, []byte(`{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"wait"}}`)))
	await("the request reusing the id")

	// The first request returns: its response is queued after its release.
	close(hold)
	queuedResponse(t, s)
	require.True(t, stdioFiled(ctx, mcpServer, 7), "the first request's release took out the entry of the request that reused its id")

	require.NoError(t, s.processMessage(ctx, []byte(cancelLine(7))))
	queuedResponse(t, s) // the reuse returned on its cancel
	require.Zero(t, filedCount(mcpServer), "an entry was left behind")
}

// A call the worker drops at the shutdown, never started, is released.
func TestStdioFiling_AToolCallDroppedAtTheShutdownIsReleased(t *testing.T) {
	mcpServer := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	mcpServer.AddTool(mcp.NewTool("count"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		t.Error("a queued call started after the shutdown")
		return mcp.NewToolResultText("ok"), nil
	})
	s, ctx := stdioReadLoop(t, mcpServer, 1)
	require.NoError(t, s.processMessage(ctx, []byte(toolCallLine(7, "count"))))
	require.True(t, stdioFiled(ctx, mcpServer, 7), "the queued call is not filed")

	// A worker picks at random between the queued call and the shutdown: it
	// is given the choice until it has taken the call.
	ended, cancel := context.WithCancel(ctx)
	cancel()
	for len(s.toolCallQueue) > 0 {
		s.workerWg.Add(1)
		s.toolCallWorker(ended)
	}
	require.False(t, stdioFiled(ctx, mcpServer, 7), "the dropped call is still filed")
}

// A call refused for a full queue is released, and the call that fills the
// queue stays filed.
func TestStdioFiling_AToolCallRefusedForAFullQueueIsReleased(t *testing.T) {
	mcpServer := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	s, ctx := stdioReadLoop(t, mcpServer, 1)
	require.NoError(t, s.processMessage(ctx, []byte(toolCallLine(1, "queued"))))
	require.NoError(t, s.processMessage(ctx, []byte(toolCallLine(2, "overflow"))))

	refusal := queuedResponse(t, s)
	require.Equal(t, "2", string(refusal.ID))
	require.NotNil(t, refusal.Error)
	require.Contains(t, refusal.Error.Message, "queue is full")
	require.True(t, stdioFiled(ctx, mcpServer, 1), "the queued call is not filed")
	require.False(t, stdioFiled(ctx, mcpServer, 2), "the refused call is still filed")

	runQueuedCalls(ctx, s)
	require.Zero(t, filedCount(mcpServer), "an entry was left behind")
}

// A call the read loop gives up on, its context ended before the queue took
// the call, is released.
func TestStdioFiling_AToolCallTheReadLoopGivesUpOnIsReleased(t *testing.T) {
	mcpServer := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	s, ctx := stdioReadLoop(t, mcpServer, 1)
	ctx, cancel := context.WithCancel(ctx)
	require.NoError(t, s.processMessage(ctx, []byte(toolCallLine(1, "queued"))))
	require.True(t, stdioFiled(ctx, mcpServer, 1), "the queued call is not filed")

	// The queue is full, so the ended context is the one way on.
	cancel()
	require.ErrorIs(t, s.processMessage(ctx, []byte(toolCallLine(2, "late"))), context.Canceled)
	require.False(t, stdioFiled(ctx, mcpServer, 2), "the call the read loop gave up on is still filed")
}

// Calls still queued when the workers end, taken by none of them, are
// released before Listen returns.
func TestStdioFiling_ToolCallsLeftInTheQueueAreReleasedWhenListenEnds(t *testing.T) {
	const queued = 40
	started := make(chan string, queued+1)
	release := make(chan struct{})
	mcpServer := stubbornTools(started, release)
	s := NewStdioServer(mcpServer)
	WithWorkerPoolSize(1)(s)
	s.SetErrorLogger(log.New(io.Discard, "", 0))

	var input strings.Builder
	for id := range queued + 1 {
		input.WriteString(toolCallLine(id, "stubborn") + "\n")
	}
	stdinReader, stdinWriter := io.Pipe()
	t.Cleanup(func() { _ = stdinWriter.Close() })
	go func() { _, _ = stdinWriter.Write([]byte(input.String())) }()
	ctx, cancel := context.WithCancel(t.Context())
	listened := make(chan error, 1)
	go func() { listened <- s.Listen(ctx, stdinReader, io.Discard) }()

	// The one worker is held in the first call; the rest wait in the queue.
	awaitStarted(t, started, "stubborn")
	require.Eventually(t, func() bool { return filedCount(mcpServer) == queued+1 }, 3*time.Second, time.Millisecond,
		"the running call and the %d queued ones are not all filed", queued)

	cancel()
	close(release)
	select {
	case err := <-listened:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("Listen did not return")
	}
	require.Zero(t, filedCount(mcpServer), "entries left behind by calls no worker took")
}

// An id the read loop finds free and the core finds taken, which a request
// filed beside the transport can make it, is left to the core: the request is
// refused as in flight, the error hooks see it once, and the entry that held
// the id is neither replaced nor removed.
func TestStdioFiling_AnIDTakenBesideTheTransportIsRefusedByTheCore(t *testing.T) {
	var refusals atomic.Int64
	hooks := &Hooks{}
	hooks.AddOnError(func(_ context.Context, _ any, _ mcp.MCPMethod, _ any, err error) {
		if errors.Is(err, ErrRequestIDInFlight) {
			refusals.Add(1)
		}
	})
	mcpServer := NewMCPServer("test", "1.0.0", WithHooks(hooks))
	s, ctx := stdioReadLoop(t, mcpServer, 1)
	key, ok := inflightKey(ctx, int64(7))
	require.True(t, ok)
	fired := false
	holder := &inflightRequest{cancel: func() { fired = true }}
	mcpServer.inflightCancels.Store(key, holder)

	require.NoError(t, s.processMessage(ctx, []byte(pingLine(7))))
	refusal := queuedResponse(t, s)
	require.True(t, isInFlightRefusal(refusal), "the request on a taken id: %s", refusal.raw)
	s.requestWg.Wait()
	require.EqualValues(t, 1, refusals.Load(), "error hooks that saw the refusal")
	stored, _ := mcpServer.inflightCancels.Load(key)
	require.Same(t, holder, stored, "the entry holding the id was replaced or removed")
	require.False(t, fired, "the request holding the id was cancelled")
}

// A handler that ends its goroutine, as a failed assertion inside one does,
// leaves no filing behind: the id would be refused as in flight for the life
// of the server, in a later Listen too.
func TestStdioFiling_AHandlerThatEndsItsGoroutineIsReleased(t *testing.T) {
	mcpServer := NewMCPServer("test", "1.0.0", WithPromptCapabilities(true), WithToolCapabilities(true))
	mcpServer.AddPrompt(mcp.NewPrompt("exits"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		runtime.Goexit()
		return nil, nil
	})
	mcpServer.AddTool(mcp.NewTool("exits"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		runtime.Goexit()
		return nil, nil
	})
	t.Run("a request on its own goroutine", func(t *testing.T) {
		s, ctx := stdioReadLoop(t, mcpServer, 1)
		require.NoError(t, s.processMessage(ctx, []byte(`{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"exits"}}`)))
		s.requestWg.Wait()
		require.False(t, stdioFiled(ctx, mcpServer, 7), "the request is still filed after its handler ended its goroutine")
	})
	t.Run("a tool call in a worker", func(t *testing.T) {
		s, ctx := stdioReadLoop(t, mcpServer, 1)
		require.NoError(t, s.processMessage(ctx, []byte(toolCallLine(7, "exits"))))
		require.True(t, stdioFiled(ctx, mcpServer, 7), "the queued call is not filed")
		// The worker ends with the handler, so it runs on a goroutine of its own.
		go runQueuedCalls(ctx, s)
		require.Eventually(t, func() bool { return !stdioFiled(ctx, mcpServer, 7) }, 3*time.Second, time.Millisecond,
			"the call is still filed after its handler ended its goroutine")
	})
}

// A request is released before its answer is handed to the writer: by the
// time a client reads the answer the id is free, and a request reusing it is
// not refused as in flight.
func TestStdioFiling_ARequestIsReleasedBeforeItsAnswerIsQueued(t *testing.T) {
	mcpServer := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	mcpServer.AddTool(mcp.NewTool("answers"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	// held is a stdio server whose writer takes no answer: a request that
	// has one waits to hand it over until the test receives it, or gives up
	// at the end of the test.
	held := func(t *testing.T) (*StdioServer, context.Context) {
		s, ctx := stdioReadLoop(t, mcpServer, 1)
		s.responses = make(chan stdioResponse)
		over := make(chan struct{})
		s.listenDone = over
		t.Cleanup(func() { close(over) })
		return s, ctx
	}
	unfiledWhileItsAnswerWaits := func(t *testing.T, s *StdioServer, ctx context.Context) {
		t.Helper()
		require.Eventually(t, func() bool { return !stdioFiled(ctx, mcpServer, 7) }, 3*time.Second, time.Millisecond,
			"the request is still filed while its answer waits for the writer")
		require.Equal(t, "7", string(queuedResponse(t, s).ID))
	}
	t.Run("a request on its own goroutine", func(t *testing.T) {
		s, ctx := held(t)
		require.NoError(t, s.processMessage(ctx, []byte(pingLine(7))))
		unfiledWhileItsAnswerWaits(t, s, ctx)
	})
	t.Run("a tool call in a worker", func(t *testing.T) {
		s, ctx := held(t)
		require.NoError(t, s.processMessage(ctx, []byte(toolCallLine(7, "answers"))))
		go runQueuedCalls(ctx, s)
		unfiledWhileItsAnswerWaits(t, s, ctx)
		s.workerWg.Wait()
	})
}

// A request a handler makes of the core from inside its own, in the context
// it was given, is filed by the core as any other: the transport filed the
// handler's request, not this one, and a cancel naming it reaches it.
func TestStdioFiling_ARequestMadeFromInsideAHandlerIsFiledByTheCore(t *testing.T) {
	started := make(chan struct{}, 1)
	nestedEnded := make(chan error, 1)
	mcpServer := NewMCPServer("test", "1.0.0", WithPromptCapabilities(true))
	mcpServer.AddPrompt(mcp.NewPrompt("outer"), func(ctx context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		ServerFromContext(ctx).HandleMessage(ctx, json.RawMessage(`{"jsonrpc":"2.0","id":99,"method":"prompts/get","params":{"name":"inner"}}`))
		return &mcp.GetPromptResult{Messages: []mcp.PromptMessage{}}, nil
	})
	mcpServer.AddPrompt(mcp.NewPrompt("inner"), func(ctx context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
			nestedEnded <- context.Cause(ctx)
		case <-time.After(3 * time.Second):
			nestedEnded <- nil
		}
		return &mcp.GetPromptResult{Messages: []mcp.PromptMessage{}}, nil
	})
	s, ctx := stdioReadLoop(t, mcpServer, 1)

	require.NoError(t, s.processMessage(ctx, []byte(`{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"outer"}}`)))
	awaitClosed(t, started, "the request made from inside the handler to start")
	require.True(t, stdioFiled(ctx, mcpServer, 7), "the handler's own request is not filed")
	require.True(t, stdioFiled(ctx, mcpServer, 99), "the request made from inside the handler is not filed")

	require.NoError(t, s.processMessage(ctx, []byte(cancelLine(99))))
	select {
	case cause := <-nestedEnded:
		require.ErrorIs(t, cause, context.Canceled, "the cancel naming the request made from inside the handler did not reach it")
	case <-time.After(5 * time.Second):
		t.Fatal("the request made from inside the handler never ended")
	}
	require.Equal(t, "7", string(queuedResponse(t, s).ID))
	require.Zero(t, filedCount(mcpServer), "an entry was left behind")
}

// A cancellation the core refuses, for its JSON-RPC version, cancels nothing
// on stdio either: the request it names runs on and is answered, and its id
// stays taken until then. The two must agree: an answer dropped for a
// request the core did not cancel is lost, and an id free on stdio while
// the core holds it refuses the next request.
func TestStdioServer_ACancellationTheCoreRefusesCancelsNothing(t *testing.T) {
	cancels := map[string]string{
		"another version": `{"jsonrpc":"1.0","method":"notifications/cancelled","params":{"requestId":7}}`,
		"no version":      `{"method":"notifications/cancelled","params":{"requestId":7}}`,
		// One the core does not read whole: it reads the members on their own.
		"another version, read member by member": `{"jsonrpc":"1.0","method":"notifications/cancelled","params":{"requestId":7,"_meta":[]}}`,
		"a version that is no string":            `{"jsonrpc":2,"method":"notifications/cancelled","params":{"requestId":7}}`,
	}
	for name, cancel := range cancels {
		t.Run(name, func(t *testing.T) {
			started := make(chan struct{}, 1)
			release := make(chan struct{})
			ended := make(chan error, 1)
			mcpServer := NewMCPServer("test", "1.0.0", WithPromptCapabilities(true))
			mcpServer.AddPrompt(mcp.NewPrompt("held"), func(ctx context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
				started <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
				ended <- ctx.Err()
				return &mcp.GetPromptResult{Description: "answered", Messages: []mcp.PromptMessage{}}, nil
			})
			send, out := stdioWithWorkers(t, mcpServer, 1, nil)

			send(`{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"held"}}`)
			awaitClosed(t, started, "the request to start")
			send(cancel)
			// The read loop has taken the cancel once the request behind it
			// is answered.
			send(pingLine(8))
			awaitID(t, out, "8", "the ping read after the refused cancel")

			// The id is still taken: a second request on it is refused.
			send(pingLine(7))
			refusal := awaitID(t, out, "7", "the answer to a second request on the id")
			require.True(t, isInFlightRefusal(refusal), "a second request on the id of a request nothing cancelled: %s", refusal.raw)

			close(release)
			require.NoError(t, <-ended, "the request's context was ended by a cancel the core refused")
			answer := awaitID(t, out, "7", "the answer of the request the refused cancel named")
			require.Contains(t, string(answer.Result), "answered", "the request's answer: %s", answer.raw)
		})
	}
}

// A cancellation of the served version that does not read whole, so that the
// core reads its members on their own, is still noted: the request's context
// ends and its id is free for the next request.
func TestStdioServer_ACancellationReadMemberByMemberIsNoted(t *testing.T) {
	started := make(chan struct{}, 1)
	ended := make(chan error, 1)
	mcpServer := NewMCPServer("test", "1.0.0", WithPromptCapabilities(true))
	mcpServer.AddPrompt(mcp.NewPrompt("held"), func(ctx context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
		ended <- ctx.Err()
		return &mcp.GetPromptResult{Messages: []mcp.PromptMessage{}}, nil
	})
	send, out := stdioWithWorkers(t, mcpServer, 1, nil)

	send(`{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"held"}}`)
	awaitClosed(t, started, "the request to start")
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7,"_meta":[]}}`)
	send(pingLine(7))

	reuse := awaitID(t, out, "7", "the answer to the ping reusing the cancelled id")
	require.JSONEq(t, `{}`, string(reuse.Result), "the ping reusing the id: %s", reuse.raw)
	require.ErrorIs(t, <-ended, context.Canceled, "the cancelled request's context")
}

// stdioCancelSeeds are cancellations and near-cancellations of the request
// on "X" or on 1, on which the read loop and the core must agree.
var stdioCancelSeeds = []string{
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"jsonrpc":"2\u002e0","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"jsonrpc":"\u0032.0","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"json\u0072pc":"2.0","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"\u0058"}}`,
	`{"jsonrpc":"1.0","jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"jsonrpc":"2.0","jsonrpc":"1.0","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"jsonrpc":"2.0","jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X"},"jsonrpc":"2.0"}`,
	`{"jsonrpc":"2.0\u0000","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"jsonrpc":" 2.0","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"jsonrpc":"2.0 ","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"JSONRPC":"2.0","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"Jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"jsonrpc":2.0,"method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"jsonrpc":null,"method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"method":"notifications/cancelled","params":{"jsonrpc":"2.0","requestId":"X"}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X","_meta":{"jsonrpc":"1.0"}}}`,
	"\xef\xbb\xbf" + `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X"}}`,
	"  \t" + `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X"}}` + " \r",
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X"}} x`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1.0}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1e0}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"1"}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X","requestId":"Y"}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"RequestId":"X"}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X","RequestId":"Y"}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":[1]}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":null}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled"}`,
	`{"jsonrpc":"2.0","method":"notifications\/cancelled","params":{"requestId":"X"}}`,
	`{"jsonrpc":"2.0","Method":"notifications/cancelled","params":{"requestId":"X"}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","id":null,"params":{"requestId":"X"}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","id":"Q","params":{"requestId":"X"}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","result":{},"params":{"requestId":"X"}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X","name":5}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X","_meta":5}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X","_meta":[]}}`,
	`{"jsonrpc":"1.0","method":"notifications/cancelled","params":{"requestId":"X","_meta":[]}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X","taskId":5}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X","uri":{}}}`,
	`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"X"},"params":{"requestId":"Y"}}`,
	"{\"jsonrpc\":\"2.0\",\"method\":\"notifications/cancelled\",\"params\":{\"requestId\":\"X\xff\"}}",
	"{\"jsonrpc\":\"2.\xff0\",\"method\":\"notifications/cancelled\",\"params\":{\"requestId\":\"X\"}}",
}

// The read loop notes a cancellation exactly when the core acts on it,
// whatever the line: with a request filed on "X" and one on 1, the loop
// marks one cancelled if and only if the core ended that one's context.
func FuzzStdioCancelNotedAsTheCoreActs(f *testing.F) {
	for _, line := range stdioCancelSeeds {
		f.Add(line)
	}
	mcpServer := NewMCPServer("test", "1.0.0")
	s := NewStdioServer(mcpServer)
	s.responses = make(chan stdioResponse, 4)
	ctx := mcpServer.WithContext(f.Context(), s.session)
	f.Fuzz(func(t *testing.T, line string) {
		s.cancelled.reset()
		ids := []any{"X", int64(1)}
		var tokens [2]uint64
		var filed [2]*filedRequest
		for i, id := range ids {
			tokens[i], _ = s.cancelled.start(id)
			filed[i] = mcpServer.fileRequest(ctx, id)
			require.NotNil(t, filed[i], "the request on %v was not filed", id)
		}
		// Whatever the line gets for an answer is taken off the queue.
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range s.responses {
			}
		}()
		require.NoError(t, s.processMessage(ctx, []byte(line)))
		s.requestWg.Wait()
		close(s.responses)
		<-drained
		s.responses = make(chan stdioResponse, 4)

		// Both requests are released before either is judged: one left
		// filed by a failed run would fail every run after it.
		var noted, acted [2]bool
		for i := range ids {
			noted[i], acted[i] = s.cancelled.isCancelled(tokens[i]), filed[i].Err() != nil
			mcpServer.releaseRequest(filed[i])
		}
		for i, id := range ids {
			require.Equal(t, acted[i], noted[i], "the request on %v: the core cancelled it %v, the read loop noted it %v, for %q", id, acted[i], noted[i], line)
		}
	})
}
