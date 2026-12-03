package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// On stdio the read loop takes a request's id, hands the request to a
// goroutine or the tool call queue, and reads on: a notifications/cancelled
// right behind the request must still reach it, and must leave its id free
// for the next request (BaseProtocol.md row 4). The tests below hold the
// request on its way to its handler, so the read loop takes the cancel first
// every time, instead of hoping for that order.

// P1: a request, the cancel naming it and a request reusing its id, read back
// to back: the reuse is answered and the first handler's context ends.
func TestStdioServer_ACancelReadRightAfterARequestReachesItAndFreesItsID(t *testing.T) {
	t.Run("the request held on its way to its handler", func(t *testing.T) {
		cancelHeldRequest(t, `{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"watch"}}`, "prompt watch", false)
	})
	t.Run("back to back, n=200", func(t *testing.T) {
		cancelBackToBack(t, 200, func(id int) string {
			return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"prompts/get","params":{"name":"watch"}}`, id)
		})
	})
}

// P2: the same with tools/call as the first request, held on its way from the
// worker to its handler (running), or cancelled while it waits in the queue.
func TestStdioServer_ACancelReadRightAfterAToolCallReachesItAndFreesItsID(t *testing.T) {
	t.Run("running: the call held on its way to its handler", func(t *testing.T) {
		cancelHeldRequest(t, toolCallLine(7, "watch"), "tool watch", true)
	})
	t.Run("queued", func(t *testing.T) {
		w := newWatched(t, 8)
		run := runStdio(t, newStdio(w.server, 1, 0))
		// Given a call on id 7 queued behind a call holding the one worker
		run.send(toolCallLine(1, "block"))
		awaitStarted(t, w.started, "block")
		run.send(toolCallLine(7, "watch"))
		// When the cancel for id 7 and a ping reusing id 7 are read behind it
		run.send(cancelLine(7))
		run.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
		// Then the ping is answered
		if reuse := awaitID(t, run.out, "7", "the answer to the ping reusing id 7"); !isPingResult(reuse) {
			t.Errorf("the ping reusing id 7 after the cancel of the queued call on it got %s, want the result {}", reuse.raw)
		}
		// And the cancelled call, should it start at all, starts cancelled:
		// the one worker takes the queue in order, so the marker starting
		// says the call on id 7 had its turn.
		run.send(toolCallLine(9, "marker"))
		close(w.release)
		if next := awaitAnyStart(t, w.started, "the next call after the blocking one"); next == "tool watch" {
			awaitWatchOutcome(t, w, "the call on id 7, cancelled while queued")
			awaitStarted(t, w.started, "marker")
		} else if next != "marker" {
			t.Fatalf("tool %q started after the blocking call, want the cancelled call or the marker", next)
		}
	})
	t.Run("back to back, n=200", func(t *testing.T) {
		cancelBackToBack(t, 200, func(id int) string { return toolCallLine(id, "watch") })
	})
}

// cancelHeldRequest sends request on id 7 and holds it on its way to its
// handler: the first goroutine other than the read loop to look up a value in
// the request's context waits there. Before the stdio server files the request
// on its read loop, that goroutine is the one taking the request to the core,
// which files it only then. While it waits, the read loop takes the cancel for
// id 7 and a ping behind it; then the request goes on, and a ping reuses id 7.
//
// Whether the handler starts is decided by order, never by a clock. A request
// other than a tool call is handed to a goroutine of its own and always
// reaches its handler, so the test waits for its start. A tool call runs on
// the one worker, which may drop it as cancelled: a marker call queued behind
// it starts first exactly when it was dropped.
func cancelHeldRequest(t *testing.T, request, handler string, toolCall bool) {
	w := newWatched(t, 8)
	gate := newRequestGate(t)
	s := newStdio(w.server, 1, 0)
	s.SetContextFunc(gate.contextFunc)
	run := runStdio(t, s)
	gate.learnReadLoop(t, run)

	// Given the request on id 7, held on its way to its handler
	gate.arm()
	run.send(request)
	startedEarly := gate.awaitHeldOrStarted(t, w.started, handler)

	// When the read loop has taken the cancel for id 7, then the request goes
	// on, and a ping reuses id 7
	run.send(cancelLine(7))
	run.send(`{"jsonrpc":"2.0","id":8,"method":"ping"}`)
	awaitID(t, run.out, "8", "the ping read after the cancel for id 7")
	gate.open()
	started := startedEarly
	switch {
	case started:
	case !toolCall:
		if next := awaitNextStart(t, w.started, handler); next != handler {
			t.Fatalf("handler %q started, want %q", next, handler)
		}
		started = true
	default:
		run.send(toolCallLine(9, "marker"))
		switch next := awaitNextStart(t, w.started, "the cancelled call or the marker behind it"); next {
		case handler:
			started = true
		case "marker":
		default:
			t.Fatalf("handler %q started, want %q or the marker queued behind it", next, handler)
		}
	}
	run.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)

	// Then the ping reusing id 7 is answered, not refused in flight
	if reuse := awaitID(t, run.out, "7", "the answer to the ping reusing id 7"); !isPingResult(reuse) {
		t.Errorf("the ping reusing id 7, read after the cancel for id 7, got %s, want the result {}: the cancelled request was filed after its cancel and holds the id", reuse.raw)
	}
	// And the first handler, if it runs, runs with its context cancelled by
	// the cancel, not by the end of Listen, which waits for every handler
	if !started {
		t.Logf("the %s handler never started: the worker dropped the cancelled call, and the marker behind it started", handler)
		return
	}
	run.stop()
	run.awaitDone(t)
	select {
	case o := <-w.ended:
		if !o.cancelled {
			t.Errorf("the %s handler for id 7 ran with a context the cancel for id 7 never ended: only the end of Listen ended it", handler)
		}
	default:
		t.Errorf("the %s handler for id 7 never ended, though Listen returned", handler)
	}
}

// cancelBackToBack writes n triples back to back: request(id), the cancel for
// id, and a ping reusing id. Every ping is answered with its result, none is
// refused in flight, and every cancelled handler that starts sees its context
// end.
func cancelBackToBack(t *testing.T, n int, request func(id int) string) {
	w := newWatched(t, n)
	run := runStdio(t, newStdio(w.server, 64, 2*n))

	// Given and when: n triples, written back to back
	for i := range n {
		id := 1000 + i
		run.send(request(id) + "\n" + cancelLine(id) + "\n" + fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, id))
	}

	// Then every ping reusing an id is answered: the cancelled request's
	// answer is never written, so the one answer on each id is the ping's
	verdicts := map[string]stdioLine{}
	deadline := time.After(10 * time.Second)
	for len(verdicts) < n {
		select {
		case line := <-run.out:
			if _, seen := verdicts[string(line.ID)]; !seen {
				verdicts[string(line.ID)] = line
			}
		case <-deadline:
			t.Fatalf("n=%d: %d ids answered within 10s, want all", n, len(verdicts))
		}
	}
	var refused, other []string
	for id, line := range verdicts {
		switch {
		case isPingResult(line):
		case isInFlightRefusal(line):
			refused = append(refused, id)
		default:
			other = append(other, line.raw)
		}
	}
	slices.Sort(refused)

	// And every cancelled handler that started saw its context end by its
	// cancel. A handler whose cancel was missed waits until Listen ends,
	// which waits for every handler and tells its own end apart.
	run.stop()
	run.awaitDone(t)
	cancelled, uncancelled := 0, 0
	for len(w.ended) > 0 {
		if o := <-w.ended; o.cancelled {
			cancelled++
		} else {
			uncancelled++
		}
	}
	if len(refused) > 0 || uncancelled > 0 || len(other) > 0 {
		t.Errorf("n=%d triples (request, cancel, ping reusing the id): %d pings refused in flight (want 0, ids %v), %d other answers (want 0: %v); %d handlers ran with a context the cancel never ended (want 0), %d saw it end",
			n, len(refused), firstFew(refused), len(other), firstFew(other), uncancelled, cancelled)
	}
	if cancelled+uncancelled < n {
		t.Logf("n=%d: %d cancelled requests never reached their handler", n, n-cancelled-uncancelled)
	}
}

// P3: a tool call dropped from the queue, or refused for a full one, leaves
// its id free: a later request on the id is answered.
func TestStdioServer_AToolCallDroppedOrRefusedByTheQueueLeavesItsIDFree(t *testing.T) {
	t.Run("cancelled while queued", func(t *testing.T) {
		w := newWatched(t, 8)
		run := runStdio(t, newStdio(w.server, 1, 0))
		// Given a call on id 7, queued behind a call holding the one worker,
		// cancelled, and dropped when its turn came
		run.send(toolCallLine(1, "block"))
		awaitStarted(t, w.started, "block")
		run.send(toolCallLine(7, "watch"))
		run.send(cancelLine(7))
		// The read loop takes the cancel before the ping behind it, so the
		// ping's answer says the cancel was taken before the worker is freed.
		run.send(`{"jsonrpc":"2.0","id":8,"method":"ping"}`)
		awaitID(t, run.out, "8", "the ping behind the cancel")
		run.send(toolCallLine(9, "marker"))
		close(w.release)
		if next := awaitAnyStart(t, w.started, "the next call after the blocking one"); next == "tool watch" {
			awaitWatchOutcome(t, w, "the call on id 7, cancelled while queued")
			awaitStarted(t, w.started, "marker")
		}
		awaitID(t, run.out, "9", "the marker's result")
		// When a ping reuses id 7
		run.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
		// Then it is answered
		if reuse := awaitID(t, run.out, "7", "the answer to the ping reusing id 7"); !isPingResult(reuse) {
			t.Errorf("the ping on id 7, after the call on it was dropped from the queue, got %s, want the result {}", reuse.raw)
		}
	})

	t.Run("queued when the input ended", func(t *testing.T) {
		w := newWatched(t, 8)
		s := newStdio(w.server, 1, 0)
		first := runStdio(t, s)
		// Given a call on id 7, queued behind a call holding the one worker
		// when the input ends: the shutdown drops it
		first.send(toolCallLine(1, "block"))
		awaitStarted(t, w.started, "block")
		first.send(toolCallLine(7, "watch"))
		first.endInput()
		first.awaitDone(t)
		// When the client starts again on the same server and session and
		// reuses id 7, for a ping and then for a call
		second := runStdio(t, s)
		second.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
		// Then both are answered
		if reuse := awaitID(t, second.out, "7", "the answer to the ping on id 7"); !isPingResult(reuse) {
			t.Fatalf("the ping on id 7, after the call queued on it was dropped at the end of input, got %s, want the result {}", reuse.raw)
		}
		second.send(toolCallLine(7, "marker"))
		if result := awaitID(t, second.out, "7", "the marker call's result on id 7"); result.Error != nil || !strings.Contains(string(result.Result), "marker") {
			t.Errorf("the call on id 7, after the call queued on it was dropped at the end of input, got %s, want its result", result.raw)
		}
	})

	t.Run("refused for a full queue", func(t *testing.T) {
		w := newWatched(t, 8)
		run := runStdio(t, newStdio(w.server, 1, 1))
		// Given one worker held and the one queue slot taken, a call on id 7
		// is refused as busy
		run.send(toolCallLine(1, "block"))
		awaitStarted(t, w.started, "block")
		run.send(toolCallLine(2, "marker"))
		run.send(toolCallLine(7, "watch"))
		busy := awaitID(t, run.out, "7", "the refusal of the call on id 7")
		if busy.Error == nil || busy.Error.Code != mcp.INTERNAL_ERROR || !strings.Contains(busy.Error.Message, "queue is full") {
			t.Fatalf("precondition: the call on id 7 behind a full queue got %s, want the busy refusal", busy.raw)
		}
		// When a ping reuses id 7
		run.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
		// Then it is answered
		if reuse := awaitID(t, run.out, "7", "the answer to the ping reusing id 7"); !isPingResult(reuse) {
			t.Errorf("the ping on id 7, after the call on it was refused for a full queue, got %s, want the result {}", reuse.raw)
		}
	})
}

// P4: a duplicate of a request in flight is refused -32600 "request id in
// flight", the error hooks see ErrRequestIDInFlight once, and the first
// request is left alone: its context is not cancelled, and it is answered.
// The queued tool call's case is TestStdioServer_TheRefusalReachesTheErrorHooks
// and TestStdioServer_ADuplicateOfAQueuedCallIsRefused; that a cancel naming
// the id still reaches a running or queued call is
// TestStdioServer_ARefusedDuplicateLeavesTheCancelToTheCall.
func TestStdioServer_ADuplicateOfARunningRequestIsRefusedOnceAndLeavesItAlone(t *testing.T) {
	for _, first := range []struct{ name, line, handler string }{
		{"prompts/get", `{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"hold"}}`, "prompt hold"},
		{"tools/call", toolCallLine(7, "hold"), "tool hold"},
	} {
		t.Run(first.name, func(t *testing.T) {
			var mu sync.Mutex
			var errs []error
			var ids []any
			hooks := &Hooks{}
			hooks.AddOnError(func(_ context.Context, id any, _ mcp.MCPMethod, _ any, err error) {
				mu.Lock()
				defer mu.Unlock()
				errs, ids = append(errs, err), append(ids, id)
			})
			w := newWatched(t, 8, WithHooks(hooks))
			run := runStdio(t, newStdio(w.server, 2, 0))
			// Given the first request on id 7 running
			run.send(first.line)
			awaitStarted(t, w.started, first.handler)
			// When a ping on id 7 is read
			run.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
			// Then it is refused in flight
			refusal := awaitID(t, run.out, "7", "the answer to the duplicate on id 7")
			if !isInFlightRefusal(refusal) {
				t.Fatalf("the ping on id 7 while a %s on it runs got %s, want -32600 %q", first.name, refusal.raw, ErrRequestIDInFlight.Error())
			}
			// And the error hooks saw ErrRequestIDInFlight once, for id 7
			mu.Lock()
			if len(errs) != 1 || !errors.Is(errs[0], ErrRequestIDInFlight) || fmt.Sprint(ids[0]) != "7" {
				t.Errorf("OnError saw %v for ids %v, want ErrRequestIDInFlight once, for id 7", errs, ids)
			}
			mu.Unlock()
			// And the first request is left alone: released, it finds its
			// context alive and is answered
			close(w.release)
			if result := awaitID(t, run.out, "7", "the first request's answer"); result.Error != nil || !strings.Contains(string(result.Result), `"alive"`) {
				t.Errorf("the %s on id 7, released after its duplicate was refused, got %s, want its result \"alive\": the refusal cancelled it", first.name, result.raw)
			}
		})
	}
}

// P5: no request leaves its filing for cancellation behind: once it is
// answered, has failed, panicked, was cancelled, dropped from the queue or
// refused, nothing stays filed for the stdio session, while the server runs
// and after its input ended.
func TestStdioServer_NoRequestLeavesItsFilingBehind(t *testing.T) {
	outcomes := []struct {
		name    string
		workers int
		queue   int
		// play drives the requests to their outcome and returns once each
		// has been answered or has ended.
		play func(t *testing.T, w *watched, run *stdioRun)
	}{
		{"answered", 2, 0, func(t *testing.T, w *watched, run *stdioRun) {
			run.send(`{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"quick"}}`)
			run.send(toolCallLine(8, "marker"))
			awaitResults(t, run.out, "7", "8")
		}},
		{"answered with an error", 2, 0, func(t *testing.T, w *watched, run *stdioRun) {
			run.send(`{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"fail"}}`)
			run.send(toolCallLine(8, "fail"))
			run.send(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"no such tool"}}`)
			awaitResults(t, run.out, "7", "8", "9")
		}},
		{"panicked", 2, 0, func(t *testing.T, w *watched, run *stdioRun) {
			run.send(`{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"panic"}}`)
			run.send(toolCallLine(8, "panic"))
			awaitResults(t, run.out, "7", "8")
		}},
		{"cancelled while running", 2, 0, func(t *testing.T, w *watched, run *stdioRun) {
			run.send(`{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"watch"}}`)
			awaitStarted(t, w.started, "prompt watch")
			run.send(toolCallLine(8, "watch"))
			awaitStarted(t, w.started, "tool watch")
			run.send(cancelLine(7))
			run.send(cancelLine(8))
			awaitWatchOutcome(t, w, "a cancelled request")
			awaitWatchOutcome(t, w, "a cancelled request")
		}},
		{"cancelled while queued", 1, 0, func(t *testing.T, w *watched, run *stdioRun) {
			run.send(toolCallLine(1, "block"))
			awaitStarted(t, w.started, "block")
			run.send(toolCallLine(7, "watch"))
			run.send(cancelLine(7))
			run.send(`{"jsonrpc":"2.0","id":8,"method":"ping"}`)
			awaitID(t, run.out, "8", "the ping behind the cancel")
			run.send(toolCallLine(9, "marker"))
			close(w.release)
			awaitResults(t, run.out, "1", "9")
		}},
		{"refused for a full queue", 1, 1, func(t *testing.T, w *watched, run *stdioRun) {
			run.send(toolCallLine(1, "block"))
			awaitStarted(t, w.started, "block")
			run.send(toolCallLine(2, "marker"))
			run.send(toolCallLine(7, "watch"))
			awaitID(t, run.out, "7", "the busy refusal on id 7")
			close(w.release)
			awaitResults(t, run.out, "1", "2")
		}},
		{"refused as a duplicate", 1, 0, func(t *testing.T, w *watched, run *stdioRun) {
			run.send(toolCallLine(1, "block"))
			awaitStarted(t, w.started, "block")
			run.send(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
			run.send(`{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"quick"}}`)
			awaitID(t, run.out, "1", "the first refusal on id 1")
			awaitID(t, run.out, "1", "the second refusal on id 1")
			close(w.release)
			awaitResults(t, run.out, "1")
		}},
	}
	for _, outcome := range outcomes {
		t.Run(outcome.name, func(t *testing.T) {
			w := newWatched(t, 8)
			s := newStdio(w.server, outcome.workers, outcome.queue)
			run := runStdio(t, s)
			// Given requests driven to the outcome
			outcome.play(t, w, run)
			// Then nothing stays filed while the server runs, once the
			// requests have unwound
			awaitNothingFiled(t, w.server, s, "while the server runs, after requests "+outcome.name)
			// And nothing after the input ended
			run.endInput()
			run.awaitDone(t)
			if left := stdioFilings(w.server, s); len(left) > 0 {
				t.Errorf("after requests %s and the end of input, ids %v are still filed for cancellation, want none", outcome.name, left)
			}
		})
	}

	t.Run("queued when the input ended", func(t *testing.T) {
		w := newWatched(t, 8)
		s := newStdio(w.server, 1, 0)
		run := runStdio(t, s)
		// Given a call queued behind a call holding the one worker when the
		// input ends
		run.send(toolCallLine(1, "block"))
		awaitStarted(t, w.started, "block")
		run.send(toolCallLine(7, "watch"))
		run.endInput()
		run.awaitDone(t)
		// Then nothing stays filed
		if left := stdioFilings(w.server, s); len(left) > 0 {
			t.Errorf("after a call queued at the end of input was dropped, ids %v are still filed for cancellation, want none", left)
		}
	})
}

// P3, P5: an answered request's id is free as soon as the answer is out: a
// request reusing it at once is never refused in flight, whatever handled the
// first (BaseProtocol.md row 4: reuse after the response is allowed).
func TestStdioServer_AnAnsweredRequestsIDIsFreeOnceItsAnswerIsOut(t *testing.T) {
	for _, first := range []struct{ name, line string }{
		{"prompts/get", `{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"quick"}}`},
		{"tools/call", toolCallLine(7, "marker")},
	} {
		t.Run(first.name, func(t *testing.T) {
			w := newWatched(t, 256)
			run := runStdio(t, newStdio(w.server, 2, 0))
			const n = 100
			for i := range n {
				// Given the first request on id 7 answered
				run.send(first.line)
				if answer := awaitID(t, run.out, "7", "the first request's answer"); answer.Error != nil {
					t.Fatalf("round %d: the %s on id 7 got %s, want its result", i, first.name, answer.raw)
				}
				// When a ping reuses id 7 at once
				run.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
				// Then it is answered
				if reuse := awaitID(t, run.out, "7", "the answer to the ping reusing id 7"); !isPingResult(reuse) {
					t.Fatalf("round %d of %d: the ping reusing id 7 right after the %s on it was answered got %s, want the result {}", i, n, first.name, reuse.raw)
				}
			}
		})
	}
}

// P6: on stdio a cancel closes the subscriptions/listen stream it names
// before the read loop reads on, not when the listen's own goroutine wakes to
// the cancelled context: the stream's request is filed for cancellation once
// the stream is established, and once a line read after the cancel is
// answered, the stream is gone, while the listen's goroutine is still held in
// the established hook. TestStdioListenStreamsAreFilteredAndTagged holds that
// a cancelled stream receives nothing more.
func TestStdioServer_ACancelClosesItsListenStreamBeforeTheNextLineIsRead(t *testing.T) {
	mcpServer := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	established, hold := make(chan struct{}, 1), make(chan struct{})
	releaseListen := sync.OnceFunc(func() { close(hold) })
	mcpServer.testHookListen = func(stage string) {
		if stage == "established" {
			established <- struct{}{}
			<-hold
		}
	}
	s := newStdio(mcpServer, 1, 0)
	run := runStdio(t, s)
	t.Cleanup(releaseListen)

	// Given a listen stream established on id "listen-1", its goroutine held
	run.send(`{"jsonrpc":"2.0","id":"listen-1","method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},"_meta":` + modernMetaJSON + `}}`)
	select {
	case <-established:
	case <-time.After(3 * time.Second):
		t.Fatal("the listen stream on id \"listen-1\" was never established")
	}
	if filed := stdioFilings(mcpServer, s); !slices.Contains(filed, mcp.NewRequestId("listen-1").String()) {
		t.Fatalf("the established listen stream's request is not filed for cancellation: filed %v, want \"listen-1\" among them", filed)
	}
	// When the cancel for it is read, and a line behind it is answered on the
	// read loop itself (text that is not JSON)
	run.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"listen-1"}}`)
	run.send(`{not json`)
	awaitID(t, run.out, "null", "the parse error read after the cancel")
	// Then the stream is closed
	streams, _ := s.session.SubscriptionStreams()
	for _, stream := range streams {
		if stream.ID == "listen-1" {
			t.Fatalf("the listen stream on id \"listen-1\" is still open after the read loop took its cancel, want it closed before the read loop reads on")
		}
	}
}

// watched is a server whose handlers report what happens to them: the prompt
// and the tool "watch" report their start on started, then on ended whether
// their context ended by its cancel (cancelled) rather than by the end of
// Listen or the test giving up on them; "hold" reports its start, and once
// release is closed answers "alive", or "cancelled" if its context ended;
// "block" holds until release is closed or its context ends; "marker" and the
// prompt "quick" answer at once; "fail" returns an error and "panic" panics.
type watched struct {
	server     *MCPServer
	started    chan string
	ended      chan watchOutcome
	release    chan struct{}
	giveUp     chan struct{}
	giveUpOnce func()
}

type watchOutcome struct {
	handler   string
	cancelled bool
}

func newWatched(t *testing.T, capacity int, opts ...ServerOption) *watched {
	t.Helper()
	w := &watched{
		started: make(chan string, capacity+8),
		ended:   make(chan watchOutcome, capacity+8),
		release: make(chan struct{}),
		giveUp:  make(chan struct{}),
	}
	w.giveUpOnce = sync.OnceFunc(func() { close(w.giveUp) })
	t.Cleanup(w.giveUpOnce)
	w.server = NewMCPServer("test", "1.0.0", append([]ServerOption{WithToolCapabilities(true), WithPromptCapabilities(true)}, opts...)...)
	watch := func(ctx context.Context, handler string) {
		w.started <- handler
		select {
		case <-ctx.Done():
			w.ended <- watchOutcome{handler, !errors.Is(context.Cause(ctx), errListenStopped)}
		case <-w.giveUp:
			w.ended <- watchOutcome{handler, false}
		}
	}
	prompt := func(name string, handle func(context.Context) (*mcp.GetPromptResult, error)) {
		w.server.AddPrompt(mcp.NewPrompt(name), func(ctx context.Context, _ mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return handle(ctx)
		})
	}
	tool := func(name string, handle func(context.Context) (*mcp.CallToolResult, error)) {
		w.server.AddTool(mcp.NewTool(name), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return handle(ctx)
		})
	}
	prompt("watch", func(ctx context.Context) (*mcp.GetPromptResult, error) {
		watch(ctx, "prompt watch")
		return &mcp.GetPromptResult{Messages: []mcp.PromptMessage{}}, nil
	})
	// hold reports whether its context is still alive once released.
	hold := func(ctx context.Context, handler string) string {
		w.started <- handler
		select {
		case <-w.release:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			return "cancelled"
		}
		return "alive"
	}
	prompt("hold", func(ctx context.Context) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Description: hold(ctx, "prompt hold"), Messages: []mcp.PromptMessage{}}, nil
	})
	tool("hold", func(ctx context.Context) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(hold(ctx, "tool hold")), nil
	})
	prompt("quick", func(context.Context) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []mcp.PromptMessage{}}, nil
	})
	prompt("fail", func(context.Context) (*mcp.GetPromptResult, error) { return nil, errors.New("the prompt failed") })
	prompt("panic", func(context.Context) (*mcp.GetPromptResult, error) { panic("the prompt panicked") })
	tool("watch", func(ctx context.Context) (*mcp.CallToolResult, error) {
		watch(ctx, "tool watch")
		return mcp.NewToolResultText("watched"), nil
	})
	tool("block", func(ctx context.Context) (*mcp.CallToolResult, error) {
		w.started <- "block"
		select {
		case <-w.release:
		case <-ctx.Done():
		}
		return mcp.NewToolResultText("done"), nil
	})
	tool("marker", func(context.Context) (*mcp.CallToolResult, error) {
		w.started <- "marker"
		return mcp.NewToolResultText("marker"), nil
	})
	tool("fail", func(context.Context) (*mcp.CallToolResult, error) { return nil, errors.New("the tool failed") })
	tool("panic", func(context.Context) (*mcp.CallToolResult, error) { panic("the tool panicked") })
	return w
}

// awaitWatchOutcome fails the test unless the next "watch" handler to end saw
// its context end within a few seconds.
func awaitWatchOutcome(t *testing.T, w *watched, describe string) {
	t.Helper()
	select {
	case o := <-w.ended:
		if !o.cancelled {
			t.Errorf("%s: its %s handler ended without its context ending", describe, o.handler)
		}
	case <-time.After(3 * time.Second):
		t.Errorf("%s: its handler ran with a context that did not end within 3s, want it cancelled", describe)
	}
}

// newStdio is a stdio server over mcpServer with the given tool call workers
// and queue size (0 keeps the default), logging nowhere.
func newStdio(mcpServer *MCPServer, workers, queue int) *StdioServer {
	s := NewStdioServer(mcpServer)
	s.SetErrorLogger(log.New(io.Discard, "", 0))
	WithWorkerPoolSize(workers)(s)
	if queue > 0 {
		WithQueueSize(queue)(s)
	}
	return s
}

// stdioRun is one Listen of a stdio server over pipes.
type stdioRun struct {
	send     func(line string) // never blocks the test on a stalled read loop
	out      <-chan stdioLine
	endInput func() // closes stdin once every line sent is written: the end of input
	stop     func() // cancels Listen's context with errListenStopped as its cause
	done     <-chan struct{}
}

// errListenStopped is the cause a test's stop gives Listen's context: a
// handler whose context ends with it was not ended by its own cancel.
var errListenStopped = errors.New("the test stopped Listen")

// runStdio runs Listen on s until the test ends or endInput is called; a
// later runStdio on the same s starts once this one's Listen returned.
func runStdio(t *testing.T, s *StdioServer) *stdioRun {
	t.Helper()
	messages := make(chan stdioLine, 1024)
	stdoutReader, stdoutWriter := io.Pipe()
	go func() {
		scanner := bufio.NewScanner(stdoutReader)
		for scanner.Scan() {
			line := stdioLine{raw: scanner.Text()}
			if json.Unmarshal(scanner.Bytes(), &line) == nil {
				messages <- line
			}
		}
	}()
	stdinReader, stdinWriter := io.Pipe()
	ctx, cancelCause := context.WithCancelCause(t.Context())
	cancel := func() { cancelCause(errListenStopped) }
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Listen(ctx, stdinReader, stdoutWriter)
		_ = stdoutWriter.Close()
	}()
	lines := make(chan string, 1024)
	go func() {
		defer func() { _ = stdinWriter.Close() }()
		for line := range lines {
			if _, err := stdinWriter.Write([]byte(line + "\n")); err != nil {
				return
			}
		}
	}()
	endInput := sync.OnceFunc(func() { close(lines) })
	t.Cleanup(func() {
		cancel()
		_ = stdinReader.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("Listen did not return within 3s of its cancel")
		}
		endInput()
		_ = stdoutReader.Close()
	})
	return &stdioRun{send: func(line string) { lines <- line }, out: messages, endInput: endInput, stop: cancel, done: done}
}

// awaitDone fails the test unless Listen returns within a few seconds.
func (r *stdioRun) awaitDone(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		t.Fatal("Listen did not return within 5s of the end of input")
	}
}

// requestGate holds, once armed, the first goroutine other than the read loop
// to look up a value in a request's context, until it is opened. Requests get
// their context from the one the stdio server's context func returns, so every
// lookup that reaches that context passes the gate. Goroutines are told apart
// by their runtime ids: the read loop is the goroutine that runs the context
// func, the one Listen runs on, and any that looks a value up while
// learnReadLoop has the read loop take a cancel.
type requestGate struct {
	mu       sync.Mutex
	readLoop map[uint64]bool
	learning bool
	armed    bool
	held     chan struct{}
	release  chan struct{}
	open     func()
}

func newRequestGate(t *testing.T) *requestGate {
	g := &requestGate{readLoop: map[uint64]bool{}, held: make(chan struct{}), release: make(chan struct{})}
	g.open = sync.OnceFunc(func() { close(g.release) })
	t.Cleanup(g.open)
	return g
}

// gatedContext is a context whose value lookups pass the gate first.
type gatedContext struct {
	context.Context
	gate *requestGate
}

func (c gatedContext) Value(key any) any {
	c.gate.pass()
	return c.Context.Value(key)
}

func (g *requestGate) contextFunc(ctx context.Context) context.Context {
	g.mu.Lock()
	g.readLoop[goroutineID()] = true
	g.mu.Unlock()
	return gatedContext{Context: ctx, gate: g}
}

func (g *requestGate) pass() {
	id := goroutineID()
	g.mu.Lock()
	if g.learning {
		g.readLoop[id] = true
	}
	if !g.armed || g.readLoop[id] {
		g.mu.Unlock()
		return
	}
	g.armed = false
	g.mu.Unlock()
	close(g.held)
	<-g.release
}

// learnReadLoop has the read loop take a cancel naming no request, which looks
// up the session in the context, and then text that is not JSON, answered on
// the read loop itself; every goroutine looking a value up meanwhile is the
// read loop.
func (g *requestGate) learnReadLoop(t *testing.T, run *stdioRun) {
	t.Helper()
	g.mu.Lock()
	g.learning = true
	g.mu.Unlock()
	run.send(cancelLine(424242))
	run.send(`{not json`)
	awaitID(t, run.out, "null", "the parse error that ends learning the read loop")
	g.mu.Lock()
	g.learning = false
	g.mu.Unlock()
}

func (g *requestGate) arm() {
	g.mu.Lock()
	g.armed = true
	g.mu.Unlock()
}

// awaitHeldOrStarted waits until the gate holds a goroutine, or the handler
// starts without one held, and then disarms the gate: it reports whether the
// handler started.
func (g *requestGate) awaitHeldOrStarted(t *testing.T, started <-chan string, handler string) bool {
	t.Helper()
	select {
	case <-g.held:
		return false
	case name := <-started:
		if name != handler {
			t.Fatalf("handler %q started, want %q", name, handler)
		}
		g.mu.Lock()
		g.armed = false
		g.mu.Unlock()
		return true
	case <-time.After(3 * time.Second):
		t.Fatalf("the request was neither held nor did its %s handler start within 3s", handler)
		return false
	}
}

// awaitNextStart returns the next handler to start. Something always starts
// where it is called, so the 10s bound is a net for a hung server, never a
// verdict.
func awaitNextStart(t *testing.T, started <-chan string, describe string) string {
	t.Helper()
	select {
	case name := <-started:
		return name
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not start within 10s", describe)
		return ""
	}
}

// awaitAnyStart returns the next handler to start.
func awaitAnyStart(t *testing.T, started <-chan string, describe string) string {
	t.Helper()
	select {
	case name := <-started:
		return name
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s to start", describe)
		return ""
	}
}

// awaitResults waits for one answer on each id, in any order.
func awaitResults(t *testing.T, out <-chan stdioLine, ids ...string) {
	t.Helper()
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	deadline := time.After(3 * time.Second)
	for len(want) > 0 {
		select {
		case line := <-out:
			delete(want, string(line.ID))
		case <-deadline:
			t.Fatalf("timed out waiting for the answers on ids %v", slices.Sorted(func(yield func(string) bool) {
				for id := range want {
					if !yield(id) {
						return
					}
				}
			}))
		}
	}
}

// stdioFilings lists the ids filed for cancellation under s's session.
func stdioFilings(mcpServer *MCPServer, s *StdioServer) []string {
	var ids []string
	mcpServer.inflightCancels.Range(func(key, _ any) bool {
		if k, ok := key.(inflightID); ok && k.session == s.session.SessionID() {
			ids = append(ids, k.id)
		}
		return true
	})
	slices.Sort(ids)
	return ids
}

// awaitNothingFiled fails the test unless nothing is filed for s's session
// within a few seconds: a request's filing is taken out as its handling
// unwinds, after its answer may already be out.
func awaitNothingFiled(t *testing.T, mcpServer *MCPServer, s *StdioServer, describe string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		left := stdioFilings(mcpServer, s)
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: ids %v are still filed for cancellation after 3s, want none", describe, left)
		}
		time.Sleep(time.Millisecond)
	}
}

// cancelLine is a notifications/cancelled naming the integer id.
func cancelLine(id int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%d}}`, id)
}

// isPingResult reports whether line is a ping's result, {}.
func isPingResult(line stdioLine) bool {
	return line.Error == nil && string(line.Result) == "{}"
}

// firstFew is at most the first five of items, for a failure message.
func firstFew[T any](items []T) []T {
	return items[:min(len(items), 5)]
}
