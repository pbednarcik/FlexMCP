package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// countedStreamSession is a stream session of a type the server does not know
// as its own, which counts the streams opened on it.
type countedStreamSession struct {
	*streamSession
	opens atomic.Int64
}

func (s *countedStreamSession) OpenSubscriptionStream(id any, filter mcp.SubscriptionFilter) {
	s.opens.Add(1)
	s.streamSession.OpenSubscriptionStream(id, filter)
}

// listenRig serves subscriptions/listen requests of one long-lived session
// through the core, which files each for cancellation, as the in-process
// transport does.
type listenRig struct {
	t       *testing.T
	srv     *MCPServer
	session SessionWithSubscriptionStreams
	ctx     context.Context
	notes   <-chan mcp.JSONRPCNotification
	opens   func() int64 // streams opened, when the session counts them
}

// listenRigKinds are the sessions a rig runs on: one of the server's own,
// whose streams it opens and closes as their owner, and one it knows only by
// the exported interface.
var listenRigKinds = []string{"in-process session", "a session of another type"}

func newListenRig(t *testing.T, kind string, opts ...ServerOption) *listenRig {
	t.Helper()
	rig := &listenRig{t: t}
	rig.srv = NewMCPServer("test", "1.0.0", append([]ServerOption{WithToolCapabilities(true)}, opts...)...)
	if kind == listenRigKinds[0] {
		session := NewInProcessSession("listen-rig")
		session.Initialize()
		rig.session, rig.notes = session, session.ClientNotifications()
	} else {
		session := &countedStreamSession{streamSession: newStreamSession()}
		rig.session, rig.notes, rig.opens = session, session.notify, session.opens.Load
	}
	require.NoError(t, rig.srv.RegisterSession(t.Context(), rig.session))
	rig.ctx = rig.srv.WithContext(t.Context(), rig.session)
	return rig
}

// listen serves a listen request for tool list changes on id in the
// background and returns a channel closed once it has returned. The test's
// end cancels it.
func (r *listenRig) listen(id string) <-chan struct{} {
	r.t.Helper()
	return r.listenFor(id, `{"toolsListChanged":true}`)
}

// listenFor is listen for the notifications named.
func (r *listenRig) listenFor(id, notifications string) <-chan struct{} {
	r.t.Helper()
	line := fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"subscriptions/listen","params":{"notifications":%s,"_meta":%s}}`, id, notifications, modernMetaJSON)
	returned := make(chan struct{})
	ctx := r.ctx
	go func() {
		defer close(returned)
		// A panic that reaches the listen fails the test, not the package.
		defer func() {
			if reached := recover(); reached != nil {
				r.t.Errorf("the listen on %s panicked: %v", id, reached)
			}
		}()
		r.srv.HandleMessage(ctx, json.RawMessage(line))
	}()
	r.t.Cleanup(func() {
		// The cancel is given up on rather than waited for: where a defect
		// holds the request for good, the test fails and the package goes on.
		cancelled := make(chan struct{})
		go func() {
			defer close(cancelled)
			r.cancel(id)
		}()
		select {
		case <-cancelled:
		case <-time.After(3 * time.Second):
			r.t.Errorf("timed out waiting for the cancel of the listen on %s at the end of the test", id)
			return
		}
		awaitClosed(r.t, returned, "the listen on "+id+" to return at the end of the test")
	})
	return returned
}

// cancel has the core take a cancellation of the request on id.
func (r *listenRig) cancel(id string) {
	r.srv.HandleMessage(r.ctx, json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%q}}`, id)))
}

// next is the next notification the session was sent, which must be method
// on the stream id.
func (r *listenRig) next(method, id, describe string) {
	r.t.Helper()
	select {
	case note := <-r.notes:
		require.Equal(r.t, method, note.Method, describe)
		require.Equal(r.t, id, note.Params.Meta[mcp.MetaKeySubscriptionID], describe)
	case <-time.After(3 * time.Second):
		r.t.Fatalf("timed out waiting for %s", describe)
	}
}

// reaches asserts that the stream on id is the session's one open stream and
// that a list change is delivered on it. The stream is awaited: a listen is
// acknowledged before it records its stream.
func (r *listenRig) reaches(id, describe string) {
	r.t.Helper()
	var streams []SubscriptionStream
	require.Eventually(r.t, func() bool {
		streams, _ = r.session.SubscriptionStreams()
		return len(streams) == 1
	}, 3*time.Second, time.Millisecond, "%s: no single open stream", describe)
	require.Equal(r.t, id, streams[0].ID, describe)
	r.srv.AddTool(mcp.NewTool("changed"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	r.next(toolsChanged, id, describe+": a list change on the stream")
}

// holdFirst returns a func that blocks its first caller until release is
// called, which the end of the test does at the latest, and closes held once
// that caller is in it. It is called before the test's first listen, so that
// a failed test lets the held caller go after its listens are cancelled.
func holdFirst(t *testing.T) (hold func(), held chan struct{}, release func()) {
	held = make(chan struct{})
	gate := make(chan struct{})
	release = sync.OnceFunc(func() { close(gate) })
	var taken atomic.Bool
	t.Cleanup(release)
	return func() {
		if taken.CompareAndSwap(false, true) {
			close(held)
			<-gate
		}
	}, held, release
}

// A listen request cancelled once it is acknowledged and before it records
// its stream records none: the request that took its id meanwhile keeps the
// stream it opened, and what is broadcast reaches it.
func TestSubscriptionsListen_AListenCancelledBeforeItOpensLeavesTheReuseOfItsIDItsStream(t *testing.T) {
	for _, kind := range listenRigKinds {
		t.Run(kind, func(t *testing.T) {
			rig := newListenRig(t, kind)
			hold, held, release := holdFirst(t)
			established := make(chan struct{}, 2)
			rig.srv.testHookListen = func(stage string) {
				switch stage {
				case "gap":
					hold()
				case "established":
					established <- struct{}{}
				}
			}

			first := rig.listen("L")
			rig.next(acknowledged, "L", "the first listen's acknowledgement")
			awaitClosed(t, held, "the first listen to reach the gap")
			rig.cancel("L")

			rig.listen("L")
			rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
			awaitClosed(t, established, "the listen reusing the id to be established")

			release()
			awaitClosed(t, first, "the cancelled listen to return")
			rig.reaches("L", "after the cancelled listen returned")
		})
	}
}

// A cancelled listen request that returns after its id was taken again
// closes its own stream and no other.
func TestSubscriptionsListen_ACancelledListensReturnLeavesTheReuseOfItsIDItsStream(t *testing.T) {
	for _, kind := range listenRigKinds {
		t.Run(kind, func(t *testing.T) {
			rig := newListenRig(t, kind)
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
			rig.cancel("L")
			awaitClosed(t, held, "the cancelled listen to see its cancel")
			streams, _ := rig.session.SubscriptionStreams()
			require.Empty(t, streams, "the cancel left the cancelled listen's stream open")

			rig.listen("L")
			rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
			awaitClosed(t, established, "the listen reusing the id to be established")

			release()
			awaitClosed(t, first, "the cancelled listen to return")
			rig.reaches("L", "after the cancelled listen returned")
		})
	}
}

// A listen request cancelled before its handler runs sends no
// acknowledgement and records no stream: nothing more is sent for a
// cancelled request.
func TestSubscriptionsListen_AListenCancelledBeforeItsHandlerRunsSendsAndOpensNothing(t *testing.T) {
	for _, kind := range listenRigKinds {
		t.Run(kind, func(t *testing.T) {
			hold, held, release := holdFirst(t)
			hooks := &Hooks{}
			hooks.AddOnRequestInitialization(func(context.Context, any, any) error {
				hold()
				return nil
			})
			rig := newListenRig(t, kind, WithHooks(hooks))

			first := rig.listen("L")
			awaitClosed(t, held, "the listen to be held on its way to its handler")
			rig.cancel("L")
			release()
			awaitClosed(t, first, "the cancelled listen to return")

			select {
			case note := <-rig.notes:
				t.Fatalf("a listen cancelled before its handler ran was sent %s", note.Method)
			default:
			}
			streams, _ := rig.session.SubscriptionStreams()
			require.Empty(t, streams, "a listen cancelled before its handler ran left a stream")
			if rig.opens != nil {
				require.Zero(t, rig.opens(), "streams opened by a listen cancelled before its handler ran")
			}
		})
	}
}

// The same when the request's context ended some other way, the end of its
// session's transport for one: a handler that starts after it acknowledges
// and records nothing.
func TestSubscriptionsListen_AListenWhoseContextEndedSendsAndOpensNothing(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	session := &countedStreamSession{streamSession: newStreamSession()}
	require.NoError(t, srv.RegisterSession(t.Context(), session))
	ctx, cancel := context.WithCancel(srv.WithContext(t.Context(), session))
	ctx = WithRequestProtocolInfo(ctx, &RequestProtocolInfo{Modern: true, ProtocolVersion: mcp.ProtocolVersion20260728})
	cancel()

	_, requestErr := srv.handleSubscriptionsListen(ctx, "L", mcp.SubscriptionsListenRequest{
		Params: mcp.SubscriptionsListenParams{Notifications: mcp.SubscriptionFilter{ToolsListChanged: true}},
	})
	require.Nil(t, requestErr)
	require.Zero(t, len(session.notify), "a listen whose context had ended was acknowledged")
	require.Zero(t, session.opens.Load(), "streams opened by a listen whose context had ended")

	// The same of a request the core filed.
	srv.HandleMessage(ctx, json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":"L","method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},"_meta":%s}}`, modernMetaJSON)))
	require.Zero(t, len(session.notify), "a filed listen whose context had ended was acknowledged")
	require.Zero(t, session.opens.Load(), "streams opened by a filed listen whose context had ended")
}

// On the server's own sessions a stream is closed by the request that opened
// it and by no other: a close that comes after a later request recorded a
// stream on the id leaves that stream open.
func TestSubscriptionStreams_ACloseForgetsOnlyTheStreamItsRequestOpened(t *testing.T) {
	var session InProcessSession
	filter := mcp.SubscriptionFilter{ToolsListChanged: true}
	first, second := streamOf(&session, "L", filter), streamOf(&session, "L", filter)

	first.open()
	second.open()
	first.close()
	streams, _ := session.SubscriptionStreams()
	require.Len(t, streams, 1, "the first request's close forgot the stream of the request that took its id")

	second.close()
	streams, _ = session.SubscriptionStreams()
	require.Empty(t, streams, "a request's close left its own stream open")

	// A request that recorded nothing forgets nothing.
	first.open()
	streamOf(&session, "L", filter).close()
	streams, _ = session.SubscriptionStreams()
	require.Len(t, streams, 1, "a request that opened no stream closed another's")
}

// A cancel by notification and what a request does unless cancelled are one
// step each: once the cancel has begun, even before the request's context
// has ended, nothing is opened; a stream opened before it is closed by the
// cancel, before the context ends.
func TestInflightRequest_ACancelPrecedesOrFollowsTheOpenWhole(t *testing.T) {
	t.Run("the cancel first", func(t *testing.T) {
		cancelling, gate := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(gate) })
		t.Cleanup(finish)
		request := &inflightRequest{cancel: func() {
			close(cancelling)
			<-gate
		}}
		fired := make(chan struct{})
		go func() {
			defer close(fired)
			request.fire()
		}()
		awaitClosed(t, cancelling, "the cancel to begin")

		opened := false
		require.False(t, request.openUnlessFired(func() { opened = true }, func() {}), "a request whose cancel had begun was told to go on")
		require.False(t, opened, "a stream was opened after the cancel had begun")
		finish()
		awaitClosed(t, fired, "the cancel to finish")
	})
	t.Run("the open first", func(t *testing.T) {
		var order []string
		request := &inflightRequest{cancel: func() { order = append(order, "context ended") }}
		require.True(t, request.openUnlessFired(
			func() { order = append(order, "opened") },
			func() { order = append(order, "closed") },
		))
		request.fire()
		require.Equal(t, []string{"opened", "closed", "context ended"}, order)
	})
}

// A listen request is judged cancelled by its own entry, not by the one
// filed on its id, which is another request's once the id was taken again.
func TestSubscriptionsListen_AListenIsCancelledByItsOwnEntryNotTheOneOnItsID(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	session := &countedStreamSession{streamSession: newStreamSession()}
	require.NoError(t, srv.RegisterSession(t.Context(), session))
	ctx, end := context.WithCancel(srv.WithContext(t.Context(), session))
	t.Cleanup(end)

	// The request's cancel has run, its context not yet ended, and the id
	// is another request's.
	own := &inflightRequest{cancel: func() {}}
	own.fire()
	key, ok := inflightKey(ctx, "L")
	require.True(t, ok)
	successor := &inflightRequest{cancel: func() {}}
	srv.inflightCancels.Store(key, successor)
	ctx = &protocolContext{
		Context:  ctx,
		info:     &RequestProtocolInfo{Modern: true, ProtocolVersion: mcp.ProtocolVersion20260728},
		inflight: own,
	}

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		_, _ = srv.handleSubscriptionsListen(ctx, "L", mcp.SubscriptionsListenRequest{
			Params: mcp.SubscriptionsListenParams{Notifications: mcp.SubscriptionFilter{ToolsListChanged: true}},
		})
	}()
	awaitClosed(t, returned, "the cancelled listen to return")
	require.Zero(t, len(session.notify), "a cancelled listen was acknowledged")
	require.Zero(t, session.opens.Load(), "streams opened by a cancelled listen")
}
