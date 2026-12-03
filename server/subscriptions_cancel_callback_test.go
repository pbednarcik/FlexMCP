package server

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// filteringStreamSession is a hookedStreamSession that is told its filter
// too, and runs onFilter inside SetSubscriptionFilter.
type filteringStreamSession struct {
	*hookedStreamSession
	onFilter func()
}

func (s *filteringStreamSession) SetSubscriptionFilter(mcp.SubscriptionFilter) {
	if s.onFilter != nil {
		s.onFilter()
	}
}

func (s *filteringStreamSession) SubscriptionFilter() (mcp.SubscriptionFilter, bool) {
	return mcp.SubscriptionFilter{}, false
}

var _ SessionWithSubscriptionFilter = (*filteringStreamSession)(nil)

// cancelSoon cancels the request on id and fails the test when the cancel
// has not returned in time, rather than wait with it.
func (r *listenRig) cancelSoon(id, describe string) {
	r.t.Helper()
	cancelled := make(chan struct{})
	go func() {
		defer close(cancelled)
		r.cancel(id)
	}()
	awaitClosed(r.t, cancelled, describe)
}

// awaitParked waits for a goroutine parked for reason, as the runtime names
// it, in function: with innermost in that function itself, else in
// anything it called. function ends with the "(" of its call, so that no
// function whose name only begins with it is taken for it. No hook tells that a goroutine waits; the runtime's
// own account of its goroutines does.
func awaitParked(t *testing.T, describe, reason, function string, innermost bool) {
	t.Helper()
	require.Eventually(t, func() bool {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		for goroutine := range strings.SplitSeq(string(buf), "\n\n") {
			header, frames, _ := strings.Cut(goroutine, "\n")
			if innermost {
				frames, _, _ = strings.Cut(frames, "\n")
			}
			if strings.Contains(header, reason) && strings.Contains(frames, function) {
				return true
			}
		}
		return false
	}, 3*time.Second, time.Millisecond, "timed out waiting for %s", describe)
}

// handsBack returns a func that sends the cancel of the listen on L from
// where it is called, the first time it is called.
func (r *listenRig) handsBack() func() {
	var handed atomic.Bool
	return func() {
		if handed.CompareAndSwap(false, true) {
			r.cancel("L")
		}
	}
}

// drain takes what the session was sent so far.
func (r *listenRig) drain() (methods []string) {
	for {
		select {
		case note := <-r.notes:
			methods = append(methods, note.Method)
		default:
			return methods
		}
	}
}

// A session of a type that is not the server's own may hand the server the
// cancel of a listen from inside any method the listen calls on it. The
// server holds nothing a cancel takes while it is in the session's code:
// the cancel returns to the session, the listen returns, each stream it
// opened is closed once, and its id is free for the next request.
func TestSubscriptionsListen_ASessionMethodThatCancelsItsOwnListenReturns(t *testing.T) {
	early := func(rig *listenRig) {
		rig.srv.AddTool(mcp.NewTool("early"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})
	}
	// resent arms a hook once the listen has recorded its stream, with a
	// list change to resend on it: one that came once it was acknowledged.
	resent := func(rig *listenRig) (armed *atomic.Bool) {
		armed = &atomic.Bool{}
		rig.srv.testHookListen = func(stage string) {
			switch stage {
			case "gap":
				early(rig)
			case "recorded":
				armed.Store(true)
			}
		}
		return armed
	}
	established := func(rig *listenRig) <-chan struct{} {
		reached := make(chan struct{}, 2)
		rig.srv.testHookListen = func(stage string) {
			if stage == "established" {
				reached <- struct{}{}
			}
		}
		return reached
	}
	cases := []struct {
		name string
		// run arranges for the session to hand the cancel back, starts the
		// listen on L and returns the channel closed at its return.
		run func(t *testing.T, rig *listenRig, session *hookedStreamSession, handBack func()) <-chan struct{}
		// sent is what the session was sent by the listen's return; nil
		// where that is not the point.
		sent []string
	}{
		{
			name: "NotificationChannel, for the acknowledgement",
			run: func(_ *testing.T, rig *listenRig, session *hookedStreamSession, handBack func()) <-chan struct{} {
				session.onChannel = handBack
				return rig.listen("L")
			},
			sent: []string{},
		},
		{
			name: "UpgradeToSSEWhenReceiveNotification, for the acknowledgement",
			run: func(_ *testing.T, rig *listenRig, session *hookedStreamSession, handBack func()) <-chan struct{} {
				session.onUpgrade = handBack
				return rig.listen("L")
			},
			sent: []string{},
		},
		{
			name: "SessionID, for the report of a channel that is full",
			run: func(_ *testing.T, rig *listenRig, session *hookedStreamSession, handBack func()) <-chan struct{} {
				for len(session.notify) < cap(session.notify) {
					session.notify <- mcp.JSONRPCNotification{Method: "filler"}
				}
				var fetched atomic.Bool
				session.onChannel = func() { fetched.Store(true) }
				session.onSessionID = func() {
					if fetched.Load() {
						handBack()
					}
				}
				return rig.listen("L")
			},
		},
		{
			name: "OpenSubscriptionStream",
			run: func(_ *testing.T, rig *listenRig, session *hookedStreamSession, handBack func()) <-chan struct{} {
				session.onOpen = func(int64) { handBack() }
				return rig.listen("L")
			},
			sent: []string{acknowledged},
		},
		{
			name: "CloseSubscriptionStream, of a listen whose context ended",
			run: func(t *testing.T, rig *listenRig, session *hookedStreamSession, handBack func()) <-chan struct{} {
				session.onClose = func(int64) { handBack() }
				reached := established(rig)
				shared := rig.ctx
				var end context.CancelFunc
				rig.ctx, end = context.WithCancel(shared)
				first := rig.listen("L")
				rig.ctx = shared
				awaitClosed(t, reached, "the listen to be established")
				end()
				return first
			},
			sent: []string{acknowledged},
		},
		{
			name: "CloseSubscriptionStream, of a listen for nothing",
			run: func(_ *testing.T, rig *listenRig, session *hookedStreamSession, handBack func()) <-chan struct{} {
				session.onClose = func(int64) { handBack() }
				return rig.listenFor("L", `{}`)
			},
			sent: []string{acknowledged},
		},
		{
			name: "CloseSubscriptionStream, of a listen cancelled",
			run: func(t *testing.T, rig *listenRig, session *hookedStreamSession, handBack func()) <-chan struct{} {
				session.onClose = func(int64) { handBack() }
				reached := established(rig)
				first := rig.listen("L")
				awaitClosed(t, reached, "the listen to be established")
				rig.cancelSoon("L", "the cancel whose close of the stream sent a second to return")
				return first
			},
			sent: []string{acknowledged},
		},
		{
			name: "SubscriptionStreams, for a list change resent",
			run: func(_ *testing.T, rig *listenRig, session *hookedStreamSession, handBack func()) <-chan struct{} {
				armed := resent(rig)
				session.onStreams = func() {
					if armed.Load() {
						handBack()
					}
				}
				return rig.listen("L")
			},
			sent: []string{acknowledged},
		},
		{
			name: "NotificationChannel, for a list change resent",
			run: func(_ *testing.T, rig *listenRig, session *hookedStreamSession, handBack func()) <-chan struct{} {
				armed := resent(rig)
				session.onChannel = func() {
					if armed.Load() {
						handBack()
					}
				}
				return rig.listen("L")
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig, session := newHookedListenRig(t)
			first := c.run(t, rig, session, rig.handsBack())
			awaitClosed(t, first, "the listen cancelled from inside its session to return")
			if sent := rig.drain(); c.sent != nil {
				require.ElementsMatch(t, c.sent, sent, "sent to the session")
			}
			rig.settled("L", session)

			rig.srv.testHookListen = nil
			rig.listen("L")
			rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
			rig.reaches("L", "after the cancelled listen returned")
		})
	}
	t.Run("SetSubscriptionFilter", func(t *testing.T) {
		inner := &hookedStreamSession{streamSession: newStreamSession()}
		session := &filteringStreamSession{hookedStreamSession: inner}
		rig := newListenRigOn(t, session, inner.notify)
		session.onFilter = rig.handsBack()

		first := rig.listen("L")
		awaitClosed(t, first, "the listen cancelled from inside its session to return")
		require.Equal(t, []string{acknowledged}, rig.drain(), "sent to the session")
		require.Zero(t, inner.opens.Load(), "streams opened by a listen cancelled before it opened one")
		rig.settled("L", inner)
	})
}

// A cancel finds a listen that has not begun to open its stream, and goes on
// once the listen's session is opening it. The cancel learns that the
// listen owes the close of a stream after it has cancelled it, not before:
// the id stays taken until the listen has closed what it opened, and a
// reuse of it meanwhile is refused.
func TestSubscriptionsListen_ACancelThatFoundAListenNotYetOpeningLeavesItsIDTaken(t *testing.T) {
	rig, session := newHookedListenRig(t)
	opening, gate := make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(open)
	session.onOpen = func(nth int64) {
		if nth == 1 {
			close(opening)
			<-gate
		}
	}
	hold, held, release := holdFirst(t)
	rig.srv.testHookListen = func(stage string) {
		if stage == "gap" {
			hold()
		}
	}

	first := rig.listen("L")
	t.Cleanup(open)
	rig.next(acknowledged, "L", "the first listen's acknowledgement")
	awaitClosed(t, held, "the first listen to reach the gap")
	finishCancel, cancelled := rig.cancelHeld("L")
	release()
	awaitClosed(t, opening, "the first listen to be opening its stream")
	finishCancel()
	awaitClosed(t, cancelled, "the cancel to return while the stream is opening")

	rig.refused("L", "a listen reusing the id while the cancelled one opens its stream")
	rig.quiet("the refused listen")

	open()
	awaitClosed(t, first, "the cancelled listen to return")
	rig.settled("L", session)

	rig.listen("L")
	rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
	rig.reaches("L", "after the cancelled listen returned")
}

// The same when the cancel comes while the listen is noting that it owes a
// close, the request held: the cancel waits for the note and then reads it.
func TestSubscriptionsListen_ACancelThatMeetsAListenNotingItsStreamLeavesItsIDTaken(t *testing.T) {
	rig, session := newHookedListenRig(t)
	opening, gate := make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(open)
	session.onOpen = func(nth int64) {
		if nth == 1 {
			close(opening)
			<-gate
		}
	}
	// The listen's second check is the one it notes the stream under.
	noting, noted := make(chan struct{}), make(chan struct{})
	finishNote := sync.OnceFunc(func() { close(noted) })
	t.Cleanup(finishNote)
	var checks atomic.Int32
	testHookUnlessFired = func() {
		if checks.Add(1) == 2 {
			close(noting)
			<-noted
		}
	}
	t.Cleanup(func() { testHookUnlessFired = nil })
	found := make(chan struct{})
	rig.srv.testHookCancel = sync.OnceFunc(func() { close(found) })

	first := rig.listen("L")
	t.Cleanup(open)
	t.Cleanup(finishNote)
	rig.next(acknowledged, "L", "the first listen's acknowledgement")
	awaitClosed(t, noting, "the first listen to be noting its stream")
	cancelled := make(chan struct{})
	go func() {
		defer close(cancelled)
		rig.cancel("L")
	}()
	awaitClosed(t, found, "the cancel to find the request")
	// The cancel is let reach the held request: one that read the note on
	// its way there has read it by then.
	awaitParked(t, "the cancel to wait for the held request", "sync.Mutex.Lock", "(*inflightRequest).fire(", false)
	finishNote()
	awaitClosed(t, opening, "the first listen to be opening its stream")
	awaitClosed(t, cancelled, "the cancel to return while the stream is opening")

	rig.refused("L", "a listen reusing the id while the cancelled one opens its stream")
	rig.quiet("the refused listen")

	open()
	awaitClosed(t, first, "the cancelled listen to return")
	rig.settled("L", session)
}

// A session that closes a stream slowly, a second cancel of the listen that
// comes while it does, and a reuse of the id after that: the listen owes
// the close until the stream is closed, so the second cancel, which waits
// for nothing, leaves the id taken and the reuse is refused. Were the id
// free, the close, which is by id, would take the stream of the reuse.
func TestSubscriptionsListen_ASecondCancelWhileTheStreamClosesLeavesTheIDTaken(t *testing.T) {
	type rigged struct {
		rig              *listenRig
		session          *hookedStreamSession
		closing          chan struct{}
		closeIt          func()
		opening          chan struct{}
		open             func()
		first, cancelled <-chan struct{}
	}
	arrange := func(t *testing.T, slowOpen bool) *rigged {
		r := &rigged{closing: make(chan struct{}), opening: make(chan struct{})}
		r.rig, r.session = newHookedListenRig(t)
		closeGate, openGate := make(chan struct{}), make(chan struct{})
		r.closeIt = sync.OnceFunc(func() { close(closeGate) })
		r.open = sync.OnceFunc(func() { close(openGate) })
		r.session.onClose = func(nth int64) {
			if nth == 1 {
				close(r.closing)
				<-closeGate
			}
		}
		r.session.onOpen = func(nth int64) {
			if nth == 1 && slowOpen {
				close(r.opening)
				<-openGate
			}
		}
		return r
	}
	// after is the rest, from the stream being closed slowly.
	after := func(t *testing.T, r *rigged) {
		rig := r.rig
		awaitClosed(t, r.closing, "the session to be closing the stream")
		rig.cancelSoon("L", "the second cancel to return while the stream is closing")
		rig.refused("L", "a listen reusing the id while the cancelled one's stream is closing")
		rig.quiet("the refused listen")

		r.closeIt()
		if r.cancelled != nil {
			awaitClosed(t, r.cancelled, "the first cancel to return")
		}
		awaitClosed(t, r.first, "the cancelled listen to return")
		require.EqualValues(t, 1, r.session.closes.Load(), "closes of the cancelled listen's stream")
		rig.settled("L", r.session)

		rig.listen("L")
		rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
		rig.reaches("L", "after the cancelled listen returned")
	}
	t.Run("closed by the first cancel", func(t *testing.T) {
		r := arrange(t, false)
		established := make(chan struct{}, 2)
		r.rig.srv.testHookListen = func(stage string) {
			if stage == "established" {
				established <- struct{}{}
			}
		}
		r.first = r.rig.listen("L")
		t.Cleanup(r.closeIt)
		r.rig.next(acknowledged, "L", "the first listen's acknowledgement")
		awaitClosed(t, established, "the first listen to be established")
		cancelled := make(chan struct{})
		go func() {
			defer close(cancelled)
			r.rig.cancel("L")
		}()
		r.cancelled = cancelled
		after(t, r)
	})
	// The listen's return waits for a close the cancel has begun: its id is
	// free once it has returned.
	t.Run("closed by the first cancel, the listen's context ended meanwhile", func(t *testing.T) {
		r := arrange(t, false)
		established, ended := make(chan struct{}, 2), make(chan struct{}, 2)
		r.rig.srv.testHookListen = func(stage string) {
			switch stage {
			case "established":
				established <- struct{}{}
			case "ended":
				ended <- struct{}{}
			}
		}
		shared := r.rig.ctx
		var end context.CancelFunc
		r.rig.ctx, end = context.WithCancel(shared)
		r.first = r.rig.listen("L")
		r.rig.ctx = shared
		t.Cleanup(r.closeIt)
		r.rig.next(acknowledged, "L", "the first listen's acknowledgement")
		awaitClosed(t, established, "the first listen to be established")
		cancelled := make(chan struct{})
		go func() {
			defer close(cancelled)
			r.rig.cancel("L")
		}()
		r.cancelled = cancelled
		awaitClosed(t, r.closing, "the session to be closing the stream")
		end()
		awaitClosed(t, ended, "the listen to see its context ended")
		awaitParked(t, "the listen's return to wait for the close the cancel began", "chan receive", "(*outsideStream).close(", true)
		after(t, r)
	})
	t.Run("closed by the listen, cancelled while it opened the stream", func(t *testing.T) {
		r := arrange(t, true)
		r.first = r.rig.listen("L")
		t.Cleanup(r.closeIt)
		t.Cleanup(r.open)
		r.rig.next(acknowledged, "L", "the first listen's acknowledgement")
		awaitClosed(t, r.opening, "the first listen to be opening its stream")
		r.rig.cancelSoon("L", "the first cancel to return while the stream is opening")
		r.open()
		after(t, r)
	})
}

// On one of the server's own sessions a list change is resent while the
// request is held: a cancel precedes the resend, which is then not sent, or
// waits for it. Sent with the request not held, a resend that read the
// streams before a cancel would be sent after it, when the stream on the id
// may be that of the request reusing it.
func TestSubscriptionsListen_AListChangeIsResentWhileTheRequestIsHeld(t *testing.T) {
	rig := newListenRig(t, listenRigKinds[0])
	rig.srv.testHookListen = func(stage string) {
		if stage == "gap" {
			rig.srv.AddTool(mcp.NewTool("early"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("ok"), nil
			})
		}
	}
	var sends atomic.Int32
	var held atomic.Bool
	rig.srv.testHookSendToStream = func() {
		if sends.Add(1) != 1 {
			return
		}
		if request := rig.filed("L"); request.mu.TryLock() {
			request.mu.Unlock()
		} else {
			held.Store(true)
		}
	}

	rig.listen("L")
	rig.next(acknowledged, "L", "the listen's acknowledgement")
	rig.next(toolsChanged, "L", "the list change resent")
	require.EqualValues(t, 1, sends.Load(), "resends to the listen's stream")
	require.True(t, held.Load(), "the request was not held while its list change was resent")
}
