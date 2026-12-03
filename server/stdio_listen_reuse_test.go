package server

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// A client may reuse a subscriptions/listen id once it has cancelled the
// listen (BaseProtocol.md row 4), and nothing more is sent for a cancelled
// request (Transports.md row 6). So the listen reusing the id is acknowledged
// and receives every list change that follows, however late the cancelled
// listen's own goroutine runs, and the cancelled listen sends nothing after
// its cancel. Each test lets the cancelled listen finish (the request hooks
// report its end) before it changes the tool list, so what the reuse misses
// is missed for good.

// L1, forced: listen L, cancel L, listen L, the first held before its handler
// acts while the cancel and the reuse are read. The same three lines written
// back to back with nothing held are
// TestStdioServer_AListenReusingACancelledListensIDBackToBackReceivesEveryChange.
func TestStdioServer_AListenReusingACancelledListensIDReceivesEveryChange(t *testing.T) {
	t.Run("the first held before its handler acts", func(t *testing.T) {
		// The first listen is held in the request-initialization hook: it is
		// filed for cancellation, and its handler has not run yet.
		held, release := make(chan struct{}), make(chan struct{})
		var mu sync.Mutex
		holding := false
		h := newListenReuseStdio(t, func(hooks *Hooks, _ *MCPServer) {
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
		})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)

		// Given the first listen on "L" held before its handler acts
		h.send(lrListenLine("L"))
		lrAwaitClosed(t, held, "the first listen never reached its request hook")
		// When the cancel and the reusing listen are read, the reuse is
		// acknowledged, and then the first goes on and ends
		h.send(lrCancelLine("L") + "\n" + lrListenLine("L"))
		h.wire.awaitAcks(t, "L", 1)
		releaseOnce()
		h.awaitEnded(t, "L", "the cancelled first listen")
		// Then the reuse receives every change, and the cancelled listen sent
		// no acknowledgement: it was cancelled before its handler ran
		h.expectReuseReceives(t, "L", "the reuse")
		if acks := h.wire.acks["L"]; acks != 1 {
			t.Errorf("%d acknowledgements tagged \"L\", want 1, the reuse's: the listen cancelled before its handler ran was acknowledged after its cancel", acks)
		}
	})
}

// L2: listen L acknowledged, then cancel L and listen L on stdio, as a client
// re-subscribing on the same id does.
func TestStdioServer_AListenReusingAnAcknowledgedListensIDReceivesEveryChange(t *testing.T) {
	h := newListenReuseStdio(t, nil)
	for i := range 50 {
		id := fmt.Sprintf("E%d", i)
		// Given a listen acknowledged on id
		h.send(lrListenLine(id))
		h.wire.awaitAcks(t, id, 1)
		// When it is cancelled and a listen reuses its id, and the cancelled
		// listen has ended
		h.send(lrCancelLine(id) + "\n" + lrListenLine(id))
		h.awaitEnded(t, id, "the cancelled listen")
		// Then the reuse receives every change
		h.expectReuseReceives(t, id, fmt.Sprintf("round %d", i))
		// And exactly two acknowledgements went out: the first's, before its
		// cancel, and the reuse's
		if acks := h.wire.acks[id]; acks != 2 {
			t.Fatalf("round %d: %d acknowledgements tagged %q, want 2", i, acks, id)
		}
		h.endListen(t, id)
	}
}

// L4: the first listen held at a point of its own (just before it opens its
// stream, or with its stream open) while the read loop takes its cancel and a
// listen reusing its id; then released. The reuse still receives, and the
// first leaves the reuse's stream alone.
func TestStdioServer_ACancelledListenReleasedLateLeavesTheReusesStreamAlone(t *testing.T) {
	for _, stage := range []string{"gap", "established"} {
		t.Run("held at "+stage, func(t *testing.T) {
			held, release, reuseEstablished := make(chan struct{}), make(chan struct{}), make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			signalReuse := sync.OnceFunc(func() { close(reuseEstablished) })
			var mu sync.Mutex
			holding := false
			h := newListenReuseStdio(t, func(_ *Hooks, mcpServer *MCPServer) {
				mcpServer.testHookListen = func(s string) {
					mu.Lock()
					if s == stage && !holding {
						holding = true
						mu.Unlock()
						close(held)
						<-release
						return
					}
					// Until the first is released, the one listen that can
					// be established is the reuse.
					reuse := holding && s == "established"
					mu.Unlock()
					if reuse {
						signalReuse()
					}
				}
			})
			t.Cleanup(releaseOnce)

			// Given the first listen on "F", acknowledged and held at stage
			h.send(lrListenLine("F"))
			lrAwaitClosed(t, held, "the first listen never reached "+stage)
			// When the read loop takes its cancel and a listen reusing "F",
			// which is established, and then the first goes on and ends
			h.send(lrCancelLine("F") + "\n" + lrListenLine("F"))
			lrAwaitClosed(t, reuseEstablished, "the listen reusing \"F\" was never established")
			releaseOnce()
			h.awaitEnded(t, "F", "the cancelled first listen")
			// Then the reuse receives every change
			h.expectReuseReceives(t, "F", "the reuse")
			// And nothing was acknowledged besides the first, before its
			// cancel, and the reuse
			if acks := h.wire.acks["F"]; acks != 2 {
				t.Errorf("%d acknowledgements tagged \"F\", want 2", acks)
			}
		})
	}
}

// listenReuseStdio is a stdio server with tool list changes, whose request
// hooks report on ended the id of each subscriptions/listen that ends,
// answered or refused, and whose listens tells which listens are
// established.
type listenReuseStdio struct {
	server  *MCPServer
	stdio   *StdioServer
	send    func(line string)
	wire    *lrWire
	ended   chan string
	listens *lrListens
	tools   int
}

// newListenReuseStdio builds the server; configure may add hooks and set
// testHookListen, which then runs before the stage is noted for listens.
func newListenReuseStdio(t *testing.T, configure func(*Hooks, *MCPServer)) *listenReuseStdio {
	t.Helper()
	h := &listenReuseStdio{ended: make(chan string, 256), listens: newLRListens()}
	hooks := &Hooks{}
	hooks.AddBeforeSubscriptionsListen(func(_ context.Context, id any, _ *mcp.SubscriptionsListenRequest) {
		h.listens.begin(fmt.Sprint(id))
	})
	hooks.AddOnSuccess(func(_ context.Context, id any, method mcp.MCPMethod, _ any, _ any) {
		if method == mcp.MethodSubscriptionsListen {
			h.listens.end()
			h.ended <- fmt.Sprint(id)
		}
	})
	hooks.AddOnError(func(_ context.Context, id any, method mcp.MCPMethod, _ any, _ error) {
		if method == mcp.MethodSubscriptionsListen {
			h.listens.end()
			h.ended <- fmt.Sprint(id)
		}
	})
	h.server = NewMCPServer("test", "1.0.0", WithToolCapabilities(true), WithHooks(hooks))
	if configure != nil {
		configure(hooks, h.server)
	}
	own := h.server.testHookListen
	h.server.testHookListen = func(stage string) {
		if own != nil {
			own(stage)
		}
		if stage == "established" {
			h.listens.establish()
		}
	}
	var out <-chan stdioLine
	h.stdio, h.send, out = stdioServerWithWorkers(t, h.server, 2, nil)
	h.wire = &lrWire{out: out, acks: map[string]int{}, changes: map[string]int{}, refusals: map[string]int{}}
	return h
}

// awaitEnded waits for the request hooks to report a listen on id ended.
func (h *listenReuseStdio) awaitEnded(t *testing.T, id, describe string) {
	t.Helper()
	select {
	case ended := <-h.ended:
		if ended != id {
			t.Fatalf("a listen on %q ended, want %s on %q", ended, describe, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("%s on %q did not end within 3s", describe, id)
	}
}

// expectReuseReceives fails the test unless, once the cancelled listen on id
// has ended, a listen on id, the reuse, is established and holds an open
// stream, and each of three tool list changes reaches it exactly once, and no
// answer on id was an error (a refused reuse). The changes start only once
// the reuse is established, that is once it has sent any list change it may
// have missed while its stream was being recorded: a change started before
// then may reach it twice by design (see listChangeCounts), which is no
// fault of a cancelled listen.
func (h *listenReuseStdio) expectReuseReceives(t *testing.T, id, describe string) {
	t.Helper()
	if !h.listens.awaitEstablished(id, 3*time.Second) {
		h.changeTools(t) // brings the counts up to date
		t.Fatalf("%s: no listen on %q was established within 3s of the cancelled listen's end, want the reuse (acknowledgements %d, refusals %d)", describe, id, h.wire.acks[id], h.wire.refusals[id])
	}
	if !h.streamOpen(id) {
		h.changeTools(t)
		t.Fatalf("%s: no stream is open on %q after the cancelled listen ended and the reuse was established, want the reuse's (acknowledgements %d, refusals %d)", describe, id, h.wire.acks[id], h.wire.refusals[id])
	}
	for change := 1; change <= 3; change++ {
		if got := h.changeTools(t); got[id] != 1 {
			t.Fatalf("%s: tool list change %d of 3 reached the listen on %q %d times, want once (acknowledgements %d, refusals %d)", describe, change, id, got[id], h.wire.acks[id], h.wire.refusals[id])
		}
	}
	if n := h.wire.refusals[id]; n > 0 {
		t.Fatalf("%s: %d error answers on %q, want none: the reuse was refused", describe, n, id)
	}
}

// endListen cancels the listen on id, waits for its end, and checks that a
// change after the cancel reaches nothing tagged id.
func (h *listenReuseStdio) endListen(t *testing.T, id string) {
	t.Helper()
	h.send(lrCancelLine(id))
	h.awaitEnded(t, id, "the cancelled reuse")
	if got := h.changeTools(t); got[id] != 0 {
		t.Fatalf("a tool list change after the cancel of the listen on %q reached it %d times, want none", id, got[id])
	}
}

// streamOpen reports whether the stdio session holds a stream on id.
func (h *listenReuseStdio) streamOpen(id string) bool {
	streams, _ := h.stdio.session.SubscriptionStreams()
	return slices.ContainsFunc(streams, func(s SubscriptionStream) bool { return fmt.Sprint(s.ID) == id })
}

// changeTools adds a tool, then pings: the writer writes every notification
// queued before the ping's answer first, so the list changes counted until
// that answer are all the change sent. It returns them by subscription id.
func (h *listenReuseStdio) changeTools(t *testing.T) map[string]int {
	t.Helper()
	h.tools++
	before := maps.Clone(h.wire.changes)
	h.server.AddTool(mcp.NewTool(fmt.Sprintf("lr-tool-%d", h.tools)), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	marker := fmt.Sprintf("lr-marker-%d", h.tools)
	h.send(`{"jsonrpc":"2.0","id":"` + marker + `","method":"ping"}`)
	h.wire.awaitResponse(t, marker)
	got := map[string]int{}
	for id, n := range h.wire.changes {
		if n > before[id] {
			got[id] = n - before[id]
		}
	}
	return got
}

// lrWire reads a stdio server's output in the test goroutine, counting the
// acknowledgements and tool list changes by subscription id and the error
// answers by request id.
type lrWire struct {
	out                     <-chan stdioLine
	acks, changes, refusals map[string]int
}

// next reads and counts one message, and returns its id as written.
func (w *lrWire) next(t *testing.T, describe string) string {
	t.Helper()
	select {
	case line := <-w.out:
		var m struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Error  any    `json:"error"`
			Params struct {
				Meta map[string]any `json:"_meta"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(line.raw), &m) != nil {
			return string(line.ID)
		}
		sub := fmt.Sprint(m.Params.Meta[mcp.MetaKeySubscriptionID])
		switch {
		case m.Method == string(mcp.MethodNotificationSubscriptionsAcknowledged):
			w.acks[sub]++
		case m.Method == string(mcp.MethodNotificationToolsListChanged):
			w.changes[sub]++
		case m.Error != nil && m.ID != nil:
			w.refusals[fmt.Sprint(m.ID)]++
		}
		return string(line.ID)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", describe)
		return ""
	}
}

// awaitAcks reads until n acknowledgements tagged id were written.
func (w *lrWire) awaitAcks(t *testing.T, id string, n int) {
	t.Helper()
	for w.acks[id] < n {
		w.next(t, fmt.Sprintf("acknowledgement %d tagged %q", n, id))
	}
}

// awaitResponse reads until the answer on the string id was written.
func (w *lrWire) awaitResponse(t *testing.T, id string) {
	t.Helper()
	for w.next(t, fmt.Sprintf("the answer on %q", id)) != `"`+id+`"` {
	}
}

// lrListenLine is a subscriptions/listen for tool list changes on the string
// id.
func lrListenLine(id string) string {
	return `{"jsonrpc":"2.0","id":"` + id + `","method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},"_meta":` + modernMetaJSON + `}}`
}

// lrCancelLine is a notifications/cancelled naming the string id.
func lrCancelLine(id string) string {
	return `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"` + id + `"}}`
}

// lrAwaitClosed fails the test unless c is closed within a few seconds.
func lrAwaitClosed(t *testing.T, c <-chan struct{}, failure string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(3 * time.Second):
		t.Fatal(failure)
	}
}

// lrListens follows each subscriptions/listen by the goroutine serving it:
// testHookListen names no request, and a listen's before hook, its stages
// and its success or error hooks all run on that one goroutine, in that
// order.
type lrListens struct {
	mu          sync.Mutex
	changed     chan struct{} // closed, and replaced, at each change
	ids         map[uint64]string
	established map[uint64]bool
}

func newLRListens() *lrListens {
	return &lrListens{changed: make(chan struct{}), ids: map[uint64]string{}, established: map[uint64]bool{}}
}

func (l *lrListens) note(update func(goroutine uint64)) {
	goroutine := goroutineID()
	l.mu.Lock()
	defer l.mu.Unlock()
	update(goroutine)
	close(l.changed)
	l.changed = make(chan struct{})
}

// begin notes that the calling goroutine serves the listen on id.
func (l *lrListens) begin(id string) {
	l.note(func(g uint64) { l.ids[g] = id })
}

// establish notes that the listen the calling goroutine serves is
// established: its stream is recorded and any list change it missed is sent.
func (l *lrListens) establish() {
	l.note(func(g uint64) { l.established[g] = true })
}

// end forgets the listen the calling goroutine served.
func (l *lrListens) end() {
	l.note(func(g uint64) {
		delete(l.ids, g)
		delete(l.established, g)
	})
}

// awaitEstablished reports whether a listen on id that has not ended is
// established, or becomes so within window.
func (l *lrListens) awaitEstablished(id string, window time.Duration) bool {
	timeout := time.After(window)
	for {
		l.mu.Lock()
		found := false
		for g, listening := range l.ids {
			found = found || listening == id && l.established[g]
		}
		changed := l.changed
		l.mu.Unlock()
		if found {
			return true
		}
		select {
		case <-changed:
		case <-timeout:
			return false
		}
	}
}

// goroutineID is the runtime's id of the calling goroutine, as its stack
// trace names it.
func goroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	field, _, _ := strings.Cut(strings.TrimPrefix(string(buf[:n]), "goroutine "), " ")
	id, err := strconv.ParseUint(field, 10, 64)
	if err != nil {
		panic("goroutineID: cannot read the goroutine id from " + strconv.Quote(string(buf[:n])))
	}
	return id
}
