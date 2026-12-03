package server

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// unfiledStreamSession is a hookedStreamSession with no id: the core files
// none of its requests, and nothing cancels one but its context.
type unfiledStreamSession struct {
	*hookedStreamSession
}

func (s *unfiledStreamSession) SessionID() string { return "" }

// listenLine is a listen request on id for notifications.
func listenLine(id, notifications string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"subscriptions/listen","params":{"notifications":%s,"_meta":%s}}`, id, notifications, modernMetaJSON))
}

// afterListenHeld returns hooks whose first after-hook of a listen blocks
// until release is called, which the end of the test does at the latest,
// and closes in once it is there.
func afterListenHeld(t *testing.T) (hooks *Hooks, in chan struct{}, release func()) {
	in = make(chan struct{})
	gate := make(chan struct{})
	release = sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	var afters atomic.Int32
	hooks = &Hooks{}
	hooks.AddAfterSubscriptionsListen(func(context.Context, any, *mcp.SubscriptionsListenRequest, *mcp.SubscriptionsListenResult) {
		if afters.Add(1) == 1 {
			close(in)
			<-gate
		}
	})
	return hooks, in, release
}

// owing counts the requests noted as owing the close of a stream.
func (r *listenRig) owing() (owed int) {
	r.srv.streamsOwed.Range(func(_, _ any) bool {
		owed++
		return true
	})
	return owed
}

// A listen cancelled while its session opened its stream keeps its id until
// it has closed that stream, and no longer: a reuse sent before the close
// is refused, one sent after it is served, though the cancelled listen has
// not returned yet, held in a hook that runs after it.
func TestSubscriptionsListen_ACancelledListenGivesItsIDUpOnceItsStreamIsClosed(t *testing.T) {
	hooks, inAfter, releaseAfter := afterListenHeld(t)
	rig, session := newHookedListenRig(t, WithHooks(hooks))
	opening, openGate := make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(openGate) })
	closing, closeGate := make(chan struct{}), make(chan struct{})
	closeIt := sync.OnceFunc(func() { close(closeGate) })
	session.onOpen = func(nth int64) {
		if nth == 1 {
			close(opening)
			<-openGate
		}
	}
	session.onClose = func(nth int64) {
		if nth == 1 {
			close(closing)
			<-closeGate
		}
	}

	first := rig.listen("L")
	t.Cleanup(releaseAfter)
	t.Cleanup(closeIt)
	t.Cleanup(open)
	rig.next(acknowledged, "L", "the first listen's acknowledgement")
	awaitClosed(t, opening, "the first listen to be opening its stream")
	rig.cancelSoon("L", "the cancel to return while the stream is opening")
	open()
	awaitClosed(t, closing, "the cancelled listen to be closing its stream")
	rig.refused("L", "a listen reusing the id before the cancelled one has closed its stream")
	rig.quiet("the refused listen")

	closeIt()
	awaitClosed(t, inAfter, "the cancelled listen to be in the hook that runs after it")
	require.Nil(t, rig.filed("L"), "the id is still taken once the cancelled listen's stream is closed")
	require.Zero(t, rig.owing(), "requests left noted as owing the close of a stream")
	rig.listen("L")
	rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
	rig.reaches("L", "while the cancelled listen is in its after-hook")
	reuse := rig.filed("L")
	require.NotNil(t, reuse, "the listen reusing the id is not filed")

	releaseAfter()
	awaitClosed(t, first, "the cancelled listen to return")
	require.Same(t, reuse, rig.filed("L"), "the cancelled listen's return took the request reusing the id out")
}

// A listen that was not cancelled keeps its id to its return, as any
// request does: its context ended and its stream closed, a reuse sent while
// a hook that runs after it has not returned is refused.
func TestSubscriptionsListen_AListenNotCancelledKeepsItsIDToItsReturn(t *testing.T) {
	hooks, inAfter, releaseAfter := afterListenHeld(t)
	rig, session := newHookedListenRig(t, WithHooks(hooks))
	established := make(chan struct{}, 2)
	rig.srv.testHookListen = func(stage string) {
		if stage == "established" {
			established <- struct{}{}
		}
	}
	shared := rig.ctx
	var end context.CancelFunc
	rig.ctx, end = context.WithCancel(shared)
	first := rig.listen("L")
	rig.ctx = shared
	t.Cleanup(releaseAfter)
	rig.next(acknowledged, "L", "the listen's acknowledgement")
	awaitClosed(t, established, "the listen to be established")

	end()
	awaitClosed(t, inAfter, "the listen to be in the hook that runs after it")
	require.EqualValues(t, 1, session.closes.Load(), "closes of the listen's stream")
	require.NotNil(t, rig.filed("L"), "a listen that was not cancelled gave its id up before it returned")
	rig.refused("L", "a listen reusing the id of one that has not returned")

	releaseAfter()
	awaitClosed(t, first, "the listen to return")
	rig.settled("L", session)
}

// A cancel closes its listen's stream and gives the id up; the listen's
// return, which finds the stream closed, gives nothing up: the id is by
// then that of the request reusing it.
func TestSubscriptionsListen_ACancelledListensReturnLeavesTheReuseOfItsIDFiled(t *testing.T) {
	rig, session := newHookedListenRig(t)
	hold, held, release := holdFirst(t)
	established := make(chan struct{}, 2)
	rig.srv.testHookListen = func(stage string) {
		switch stage {
		case "ended":
			hold()
		case "established":
			established <- struct{}{}
		}
	}
	first := rig.listen("L")
	rig.next(acknowledged, "L", "the first listen's acknowledgement")
	awaitClosed(t, established, "the first listen to be established")
	rig.cancelSoon("L", "the cancel to return")
	awaitClosed(t, held, "the cancelled listen to see its cancel")

	rig.listen("L")
	rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
	awaitClosed(t, established, "the listen reusing the id to be established")
	reuse := rig.filed("L")
	require.NotNil(t, reuse, "the listen reusing the id is not filed")

	release()
	awaitClosed(t, first, "the cancelled listen to return")
	require.Same(t, reuse, rig.filed("L"), "the cancelled listen's return took the request reusing the id out")
	require.EqualValues(t, 1, session.closes.Load(), "closes of the cancelled listen's stream")
	rig.reaches("L", "after the cancelled listen returned")
}

// A session whose close of a stream panics, or ends its goroutine, inside
// the cancel that runs it: the cancel still ends the listen, which returns,
// and the id is free. The panic reaches the cancel's caller.
func TestSubscriptionsListen_ACancelWhoseCloseOfTheStreamPanicsEndsTheListen(t *testing.T) {
	for _, how := range []string{"panics", "ends its goroutine"} {
		t.Run(how, func(t *testing.T) {
			rig, session := newHookedListenRig(t)
			established := make(chan struct{}, 2)
			rig.srv.testHookListen = func(stage string) {
				if stage == "established" {
					established <- struct{}{}
				}
			}
			session.onClose = func(nth int64) {
				if nth != 1 {
					return
				}
				if how == "panics" {
					panic("the session's close")
				}
				runtime.Goexit()
			}
			first := rig.listen("L")
			rig.next(acknowledged, "L", "the listen's acknowledgement")
			awaitClosed(t, established, "the listen to be established")
			var panicked atomic.Value
			gaveUp := make(chan struct{})
			go func() {
				defer close(gaveUp)
				defer func() {
					if reached := recover(); reached != nil {
						panicked.Store(reached)
					}
				}()
				rig.cancel("L")
			}()
			awaitClosed(t, gaveUp, "the cancel to give up")
			if how == "panics" {
				require.Equal(t, "the session's close", panicked.Load(), "the panic did not reach the cancel's caller")
			}
			awaitClosed(t, first, "the cancelled listen to return")
			require.Nil(t, rig.filed("L"), "the id is left taken")
			require.Zero(t, rig.owing(), "requests left noted as owing the close of a stream")
		})
	}
}

// A list change a cancelled listen would have resent is not sent once the
// id is another request's, wherever the cancel and the reuse found the
// resend: about to ask the session for its streams, or back from it with
// the cancelled listen's own stream in hand. The reuse is sent nothing it
// did not ask for either.
func TestSubscriptionsListen_ALateResendOfACancelledListenIsNotSentToTheReuseOfItsID(t *testing.T) {
	cases := []struct {
		name          string
		read          bool   // the resend is held once the streams are read, not before
		notifications string // what the reuse listens for
	}{
		{"held before the streams are read, the reuse listens for the same", false, `{"toolsListChanged":true}`},
		{"held once the streams are read, the reuse listens for the same", true, `{"toolsListChanged":true}`},
		{"held before the streams are read, the reuse listens for another", false, `{"promptsListChanged":true}`},
		{"held once the streams are read, the reuse listens for another", true, `{"promptsListChanged":true}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig, session := newHookedListenRig(t, WithPromptCapabilities(true))
			var armed atomic.Bool
			var gaps atomic.Int32
			established := make(chan struct{}, 2)
			rig.srv.testHookListen = func(stage string) {
				switch stage {
				case "gap":
					// A list change the first listen has to resend.
					if gaps.Add(1) == 1 {
						rig.srv.AddTool(mcp.NewTool("early"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							return mcp.NewToolResultText("ok"), nil
						})
					}
				case "recorded":
					if gaps.Load() == 1 {
						armed.Store(true)
					}
				case "established":
					established <- struct{}{}
				}
			}
			resending, gate := make(chan struct{}), make(chan struct{})
			resend := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(resend)
			hold := func() {
				if armed.CompareAndSwap(true, false) {
					close(resending)
					<-gate
				}
			}
			if c.read {
				session.onStreamsRead = hold
			} else {
				session.onStreams = hold
			}

			first := rig.listen("L")
			t.Cleanup(resend)
			rig.next(acknowledged, "L", "the first listen's acknowledgement")
			awaitClosed(t, resending, "the first listen to be resending the list change")
			rig.cancelSoon("L", "the cancel to return")
			rig.listenFor("L", c.notifications)
			rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
			awaitClosed(t, established, "the listen reusing the id to be established")

			resend()
			awaitClosed(t, first, "the cancelled listen to return")
			rig.quiet("the listen reusing the id, by the cancelled listen's resend")
		})
	}
}

// A session with no id, whose requests are not filed: a list change resent
// to a stream is still one the stream's own filter admits. The stream on
// the id here is by then that of a later listen, for another list.
func TestSubscriptionsListen_AResendOnASessionWithNoIDIsSentOnlyWhatTheStreamAdmits(t *testing.T) {
	inner := &hookedStreamSession{streamSession: newStreamSession()}
	session := &unfiledStreamSession{hookedStreamSession: inner}
	rig := newListenRigOn(t, session, inner.notify, WithPromptCapabilities(true))
	var armed atomic.Bool
	var gaps atomic.Int32
	established := make(chan struct{}, 2)
	rig.srv.testHookListen = func(stage string) {
		switch stage {
		case "gap":
			if gaps.Add(1) == 1 {
				rig.srv.AddTool(mcp.NewTool("early"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return mcp.NewToolResultText("ok"), nil
				})
			}
		case "recorded":
			if gaps.Load() == 1 {
				armed.Store(true)
			}
		case "established":
			established <- struct{}{}
		}
	}
	resending, gate := make(chan struct{}), make(chan struct{})
	resend := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(resend)
	inner.onStreams = func() {
		if armed.CompareAndSwap(true, false) {
			close(resending)
			<-gate
		}
	}
	ctx, end := context.WithCancel(rig.ctx)
	t.Cleanup(end)
	serve := func(notifications string) <-chan struct{} {
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			rig.srv.HandleMessage(ctx, listenLine("L", notifications))
		}()
		return returned
	}

	first := serve(`{"toolsListChanged":true}`)
	rig.next(acknowledged, "L", "the first listen's acknowledgement")
	awaitClosed(t, resending, "the first listen to be resending the list change")
	second := serve(`{"promptsListChanged":true}`)
	rig.next(acknowledged, "L", "the second listen's acknowledgement")
	awaitClosed(t, established, "the second listen to be established")

	resend()
	awaitClosed(t, established, "the first listen to be established")
	rig.quiet("the stream that listens for another list")
	end()
	awaitClosed(t, first, "the first listen to return")
	awaitClosed(t, second, "the second listen to return")
}

// A session with no id: a listen whose context has ended opens nothing, and
// one that ends has closed the stream it opened.
func TestSubscriptionsListen_AListenOnASessionWithNoIDOpensAndClosesItsStream(t *testing.T) {
	inner := &hookedStreamSession{streamSession: newStreamSession()}
	session := &unfiledStreamSession{hookedStreamSession: inner}
	rig := newListenRigOn(t, session, inner.notify)
	established := make(chan struct{}, 2)
	// The context of the first listen ends once it is acknowledged, before
	// it opens its stream.
	ctx, endFirst := context.WithCancel(rig.ctx)
	t.Cleanup(endFirst)
	rig.srv.testHookListen = func(stage string) {
		switch stage {
		case "gap":
			endFirst()
		case "established":
			established <- struct{}{}
		}
	}
	rig.srv.HandleMessage(ctx, listenLine("L", `{"toolsListChanged":true}`))
	rig.next(acknowledged, "L", "the acknowledgement of the listen whose context then ended")
	require.Zero(t, inner.opens.Load(), "streams opened by a listen whose context had ended")

	ctx, end := context.WithCancel(rig.ctx)
	t.Cleanup(end)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		rig.srv.HandleMessage(ctx, listenLine("L", `{"toolsListChanged":true}`))
	}()
	rig.next(acknowledged, "L", "the listen's acknowledgement")
	awaitClosed(t, established, "the listen to be established")
	rig.reaches("L", "while the listen is open")
	end()
	awaitClosed(t, returned, "the listen to return")
	require.EqualValues(t, 1, inner.opens.Load(), "streams opened")
	require.EqualValues(t, 1, inner.closes.Load(), "closes of the stream opened")
	streams, _ := inner.streamSession.SubscriptionStreams()
	require.Empty(t, streams, "the stream of a listen that returned is left open")
}

// A filed listen on a session of another type whose channel is full is
// answered as an internal error, and the error hooks hear of the channel.
func TestSubscriptionsListen_AnAcknowledgementThatCannotBeQueuedIsAnError(t *testing.T) {
	reported := make(chan error, 4)
	hooks := &Hooks{}
	hooks.AddOnError(func(_ context.Context, _ any, method mcp.MCPMethod, _ any, err error) {
		if method == "notification" {
			reported <- err
		}
	})
	rig, session := newHookedListenRig(t, WithHooks(hooks))
	for len(session.notify) < cap(session.notify) {
		session.notify <- mcp.JSONRPCNotification{Method: "filler"}
	}
	ctx, end := context.WithCancel(rig.ctx)
	t.Cleanup(end)
	answered := make(chan mcp.JSONRPCMessage, 1)
	go func() { answered <- rig.srv.HandleMessage(ctx, listenLine("L", `{"toolsListChanged":true}`)) }()
	var answer mcp.JSONRPCMessage
	select {
	case answer = <-answered:
	case <-time.After(3 * time.Second):
		t.Fatal("the listen whose acknowledgement could not be queued was not answered: it went on listening")
	}
	refusal, isError := answer.(mcp.JSONRPCError)
	require.True(t, isError, "answered %#v", answer)
	require.Equal(t, mcp.INTERNAL_ERROR, refusal.Error.Code)
	require.Contains(t, refusal.Error.Message, "sending subscriptions/acknowledged")
	select {
	case err := <-reported:
		require.ErrorIs(t, err, ErrNotificationChannelBlocked)
	case <-time.After(3 * time.Second):
		t.Fatal("the error hooks were not told of the acknowledgement that could not be queued")
	}
	require.Zero(t, session.opens.Load(), "streams opened by a listen that was not acknowledged")
	require.Nil(t, rig.filed("L"), "the id is left taken")
}

// On one of the server's own sessions a listen that ends other than by a
// cancel, its context ended or nothing to listen for, closes its stream.
func TestSubscriptionsListen_AListenThatEndsByItsContextClosesItsStream(t *testing.T) {
	for _, c := range []struct{ name, notifications string }{
		{"its context ended", `{"toolsListChanged":true}`},
		{"nothing to listen for", `{}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := newListenRig(t, listenRigKinds[0])
			established := make(chan struct{}, 2)
			rig.srv.testHookListen = func(stage string) {
				if stage == "established" {
					established <- struct{}{}
				}
			}
			shared := rig.ctx
			var end context.CancelFunc
			rig.ctx, end = context.WithCancel(shared)
			first := rig.listenFor("L", c.notifications)
			rig.ctx = shared
			awaitClosed(t, established, "the listen to be established")
			end()
			awaitClosed(t, first, "the listen to return")
			streams, _ := rig.session.SubscriptionStreams()
			require.Empty(t, streams, "the stream of a listen that returned is left open")
		})
	}
}

// The id of a listen cancelled while it opened its stream is free while the
// listen, its stream closed, resets its session's filter: a reuse sent then
// is served.
func TestSubscriptionsListen_ACancelledListensIDIsFreeWhileItsFilterIsReset(t *testing.T) {
	inner := &hookedStreamSession{streamSession: newStreamSession()}
	session := &filteringStreamSession{hookedStreamSession: inner}
	rig := newListenRigOn(t, session, inner.notify)
	opening, openGate := make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(openGate) })
	resetting, resetGate := make(chan struct{}), make(chan struct{})
	reset := sync.OnceFunc(func() { close(resetGate) })
	t.Cleanup(reset)
	t.Cleanup(open)
	inner.onOpen = func(nth int64) {
		if nth == 1 {
			close(opening)
			<-openGate
		}
	}
	var filters atomic.Int32
	session.onFilter = func() {
		// The first listen's second call is its reset.
		if filters.Add(1) == 2 {
			close(resetting)
			<-resetGate
		}
	}

	first := rig.listen("L")
	t.Cleanup(reset)
	t.Cleanup(open)
	rig.next(acknowledged, "L", "the first listen's acknowledgement")
	awaitClosed(t, opening, "the first listen to be opening its stream")
	rig.cancelSoon("L", "the cancel to return while the stream is opening")
	open()
	awaitClosed(t, resetting, "the cancelled listen to be resetting its filter")
	require.EqualValues(t, 1, inner.closes.Load(), "closes of the cancelled listen's stream by the time its filter is reset")
	require.Nil(t, rig.filed("L"), "the id is still taken while the cancelled listen resets its filter")
	rig.listen("L")
	rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
	rig.reaches("L", "while the cancelled listen resets its filter")

	reset()
	awaitClosed(t, first, "the cancelled listen to return")
}

// renamedStreamSession is a hookedStreamSession whose id changes once
// renamed is set.
type renamedStreamSession struct {
	*hookedStreamSession
	renamed atomic.Bool
}

func (s *renamedStreamSession) SessionID() string {
	if s.renamed.Load() {
		return "renamed"
	}
	return s.hookedStreamSession.SessionID()
}

// The id a cancelled listen gives up at the close of its stream is the id it
// was filed under, whatever its session calls itself by then.
func TestSubscriptionsListen_ACancelledListenGivesUpTheIDItWasFiledUnder(t *testing.T) {
	hooks, inAfter, releaseAfter := afterListenHeld(t)
	inner := &hookedStreamSession{streamSession: newStreamSession()}
	session := &renamedStreamSession{hookedStreamSession: inner}
	rig := newListenRigOn(t, session, inner.notify, WithHooks(hooks))
	opening, openGate := make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(openGate) })
	inner.onOpen = func(nth int64) {
		if nth == 1 {
			close(opening)
			<-openGate
		}
	}

	first := rig.listen("L")
	t.Cleanup(releaseAfter)
	t.Cleanup(open)
	rig.next(acknowledged, "L", "the listen's acknowledgement")
	awaitClosed(t, opening, "the listen to be opening its stream")
	filedUnder, ok := inflightKey(rig.ctx, "L")
	require.True(t, ok)
	rig.cancelSoon("L", "the cancel to return while the stream is opening")
	session.renamed.Store(true)
	open()
	awaitClosed(t, inAfter, "the cancelled listen to be in the hook that runs after it")
	_, taken := rig.srv.inflightCancels.Load(filedUnder)
	require.False(t, taken, "the id the listen was filed under is still taken once its stream is closed")

	releaseAfter()
	awaitClosed(t, first, "the cancelled listen to return")
}
