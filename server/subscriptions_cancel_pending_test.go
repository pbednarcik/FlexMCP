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

// hookedStreamSession is a stream session of a type the server does not know
// as its own, which counts its streams' opens and closes and runs a hook,
// when the test set one, inside the method the hook is named for, before
// the method does its work.
type hookedStreamSession struct {
	*streamSession
	opens, closes   atomic.Int64
	onOpen, onClose func(nth int64)
	onChannel       func() // NotificationChannel
	onUpgrade       func() // UpgradeToSSEWhenReceiveNotification
	onSessionID     func() // SessionID
	onStreams       func() // SubscriptionStreams
	onStreamsRead   func() // SubscriptionStreams, once it has read them
}

var _ SessionWithStreamableHTTPConfig = (*hookedStreamSession)(nil)

func (s *hookedStreamSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	if s.onChannel != nil {
		s.onChannel()
	}
	return s.streamSession.NotificationChannel()
}

func (s *hookedStreamSession) UpgradeToSSEWhenReceiveNotification() {
	if s.onUpgrade != nil {
		s.onUpgrade()
	}
}

func (s *hookedStreamSession) SessionID() string {
	if s.onSessionID != nil {
		s.onSessionID()
	}
	return s.streamSession.SessionID()
}

func (s *hookedStreamSession) SubscriptionStreams() ([]SubscriptionStream, bool) {
	if s.onStreams != nil {
		s.onStreams()
	}
	if s.onStreamsRead != nil {
		defer s.onStreamsRead()
	}
	return s.streamSession.SubscriptionStreams()
}

func (s *hookedStreamSession) OpenSubscriptionStream(id any, filter mcp.SubscriptionFilter) {
	if nth := s.opens.Add(1); s.onOpen != nil {
		s.onOpen(nth)
	}
	s.streamSession.OpenSubscriptionStream(id, filter)
}

func (s *hookedStreamSession) CloseSubscriptionStream(id any) {
	if nth := s.closes.Add(1); s.onClose != nil {
		s.onClose(nth)
	}
	s.streamSession.CloseSubscriptionStream(id)
}

// newHookedListenRig is a listenRig on a hookedStreamSession.
func newHookedListenRig(t *testing.T, opts ...ServerOption) (*listenRig, *hookedStreamSession) {
	t.Helper()
	session := &hookedStreamSession{streamSession: newStreamSession()}
	return newListenRigOn(t, session, session.notify, opts...), session
}

// newListenRigOn is a listenRig on session, which is sent what notes yields.
func newListenRigOn(t *testing.T, session SessionWithSubscriptionStreams, notes <-chan mcp.JSONRPCNotification, opts ...ServerOption) *listenRig {
	t.Helper()
	rig := &listenRig{t: t, session: session, notes: notes}
	rig.srv = NewMCPServer("test", "1.0.0", append([]ServerOption{WithToolCapabilities(true)}, opts...)...)
	require.NoError(t, rig.srv.RegisterSession(t.Context(), session))
	rig.ctx = rig.srv.WithContext(t.Context(), session)
	return rig
}

// settled asserts what holds of a session of a type that is not the
// server's own once every listen on id has returned: the id is free, no
// stream is open, each stream opened was closed once, and no request is
// left noted as owing a close.
func (r *listenRig) settled(id string, session *hookedStreamSession) {
	r.t.Helper()
	require.Nil(r.t, r.filed(id), "the id is left taken")
	streams, _ := session.streamSession.SubscriptionStreams()
	require.Empty(r.t, streams, "streams left open")
	require.Equal(r.t, session.opens.Load(), session.closes.Load(), "closes of the streams opened")
	owed := 0
	r.srv.streamsOwed.Range(func(_, _ any) bool {
		owed++
		return true
	})
	require.Zero(r.t, owed, "requests left noted as owing the close of a stream")
}

// refused serves a listen request on id that must be refused as in flight:
// the id is still another request's.
func (r *listenRig) refused(id, describe string) {
	r.t.Helper()
	line := fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},"_meta":%s}}`, id, modernMetaJSON)
	// Should it be served instead, it holds its stream until the end of the test.
	ctx, end := context.WithCancel(r.ctx)
	r.t.Cleanup(end)
	answered := make(chan mcp.JSONRPCMessage, 1)
	go func() { answered <- r.srv.HandleMessage(ctx, json.RawMessage(line)) }()
	select {
	case answer := <-answered:
		refusal, isError := answer.(mcp.JSONRPCError)
		require.True(r.t, isError, "%s: answered %#v", describe, answer)
		require.Equal(r.t, ErrRequestIDInFlight.Error(), refusal.Error.Message, describe)
	case <-time.After(3 * time.Second):
		r.t.Fatalf("%s: the request was served, not refused as in flight", describe)
	}
}

// filed returns the request filed on id, nil when the id is free.
func (r *listenRig) filed(id string) *inflightRequest {
	r.t.Helper()
	key, ok := inflightKey(r.ctx, id)
	require.True(r.t, ok)
	request, _ := r.srv.inflightCancels.Load(key)
	entry, _ := request.(*inflightRequest)
	return entry
}

// quiet asserts that the session was sent nothing more.
func (r *listenRig) quiet(describe string) {
	r.t.Helper()
	select {
	case note := <-r.notes:
		r.t.Fatalf("%s: the session was sent %s on %v", describe, note.Method, note.Params.Meta[mcp.MetaKeySubscriptionID])
	default:
	}
}

// cancelHeld starts a cancel of the request on id and returns once it has
// found the request and before it cancels it; release lets it go on, and
// returned is closed when it has. Only the first cancel is held.
func (r *listenRig) cancelHeld(id string) (release func(), returned <-chan struct{}) {
	r.t.Helper()
	hold, held, release := holdFirst(r.t)
	r.srv.testHookCancel = hold
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.cancel(id)
	}()
	awaitClosed(r.t, held, "the cancel to find the request")
	return release, done
}

// A session whose stream opens slowly, and a cancel and a reuse of the
// listen's id that come while it does: the id is not free until the
// cancelled listen has closed what it opened, so the reuse is refused, and a
// later one has its stream to itself.
func TestSubscriptionsListen_AReuseOfAListenStillOpeningItsStreamIsRefused(t *testing.T) {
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
	var wentOn atomic.Bool
	rig.srv.testHookListen = func(stage string) {
		if stage == "recorded" && session.opens.Load() == 1 {
			wentOn.Store(true)
		}
	}

	first := rig.listen("L")
	// Before the listen's own end, which cancels it: a cancel that waited
	// for the open would wait there for good.
	t.Cleanup(open)
	rig.next(acknowledged, "L", "the first listen's acknowledgement")
	awaitClosed(t, opening, "the first listen to be opening its stream")
	cancelled := make(chan struct{})
	go func() {
		defer close(cancelled)
		rig.cancel("L")
	}()

	// The cancel does not wait for the session.
	awaitClosed(t, cancelled, "the cancel to return while the stream is opening")

	rig.refused("L", "a listen reusing the id while the cancelled one opens its stream")
	rig.quiet("the refused listen")

	open()
	awaitClosed(t, first, "the cancelled listen to return")
	require.False(t, wentOn.Load(), "the cancelled listen went on with the stream it opened under its cancel")
	rig.settled("L", session)

	rig.listen("L")
	rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
	rig.reaches("L", "after the cancelled listen returned")
}

// A cancel does not wait on a session that is opening the request's stream:
// one whose open sends the cancel of its own request gets on, and its stream
// is closed.
func TestSubscriptionsListen_AStreamOpenThatCancelsItsOwnRequestReturns(t *testing.T) {
	rig, session := newHookedListenRig(t)
	session.onOpen = func(nth int64) {
		if nth == 1 {
			rig.cancel("L")
		}
	}

	first := rig.listen("L")
	rig.next(acknowledged, "L", "the listen's acknowledgement")
	awaitClosed(t, first, "the listen cancelled from inside its stream's open to return")
	require.EqualValues(t, 1, session.closes.Load(), "closes of the cancelled listen's stream")
	rig.settled("L", session)

	rig.listen("L")
	rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
	rig.reaches("L", "after the cancelled listen returned")
}

// A request that reuses a listen's id while the cancel of that listen is
// under way is refused: the id is free once the cancel has closed what the
// listen opened and barred it from opening anything, not before.
func TestSubscriptionsListen_AReuseSentWhileTheCancelIsUnderWayIsRefused(t *testing.T) {
	for _, kind := range listenRigKinds {
		t.Run(kind+", the listen not yet recorded", func(t *testing.T) {
			rig := newListenRig(t, kind)
			hold, held, release := holdFirst(t)
			rig.srv.testHookListen = func(stage string) {
				if stage == "gap" {
					hold()
				}
			}
			first := rig.listen("L")
			rig.next(acknowledged, "L", "the first listen's acknowledgement")
			awaitClosed(t, held, "the first listen to reach the gap")
			finishCancel, cancelled := rig.cancelHeld("L")

			rig.refused("L", "a listen reusing the id while the cancel is under way")
			release()
			finishCancel()
			awaitClosed(t, cancelled, "the cancel to return")
			awaitClosed(t, first, "the cancelled listen to return")
			rig.quiet("the cancelled and the refused listen")
			streams, _ := rig.session.SubscriptionStreams()
			require.Empty(t, streams, "streams left by the cancelled and the refused listen")

			rig.listen("L")
			rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
			rig.reaches("L", "after the cancel returned")
		})
		t.Run(kind+", the listen established", func(t *testing.T) {
			rig := newListenRig(t, kind)
			established := make(chan struct{}, 2)
			rig.srv.testHookListen = func(stage string) {
				if stage == "established" {
					established <- struct{}{}
				}
			}
			first := rig.listen("L")
			rig.next(acknowledged, "L", "the first listen's acknowledgement")
			awaitClosed(t, established, "the first listen to be established")
			finishCancel, cancelled := rig.cancelHeld("L")

			rig.refused("L", "a listen reusing the id while the cancel is under way")
			finishCancel()
			awaitClosed(t, cancelled, "the cancel to return")
			streams, _ := rig.session.SubscriptionStreams()
			require.Empty(t, streams, "the cancel left the cancelled listen's stream open")
			require.Nil(t, rig.filed("L"), "the cancel left the id taken")

			rig.listen("L")
			rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
			awaitClosed(t, established, "the listen reusing the id to be established")
			awaitClosed(t, first, "the cancelled listen to return")
			rig.reaches("L", "after the cancelled listen returned")
		})
	}
}

// Two cancels name one listen. The second runs whole while the first is
// under way, and a request takes the id: the first cancel, when it goes on,
// frees the id of the request it found and of no other.
func TestSubscriptionsListen_ASecondCancelOfAListenLeavesTheReuseOfItsIDFiled(t *testing.T) {
	for _, kind := range listenRigKinds {
		t.Run(kind, func(t *testing.T) {
			rig := newListenRig(t, kind)
			established := make(chan struct{}, 2)
			rig.srv.testHookListen = func(stage string) {
				if stage == "established" {
					established <- struct{}{}
				}
			}
			first := rig.listen("L")
			rig.next(acknowledged, "L", "the first listen's acknowledgement")
			awaitClosed(t, established, "the first listen to be established")
			finishCancel, cancelled := rig.cancelHeld("L")

			rig.cancel("L")
			awaitClosed(t, first, "the listen the second cancel cancelled to return")
			rig.listen("L")
			rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
			awaitClosed(t, established, "the listen reusing the id to be established")
			reuse := rig.filed("L")
			require.NotNil(t, reuse, "the listen reusing the id is not filed")

			finishCancel()
			awaitClosed(t, cancelled, "the first cancel to return")
			require.Same(t, reuse, rig.filed("L"), "the first cancel took the request reusing the id out")
			rig.reaches("L", "after the first cancel went on")
		})
	}
}

// A cancel finds a listen whose own context then ends: the listen returns
// and a request takes its id before the cancel goes on. The cancel closes
// nothing a second time and frees no id.
func TestSubscriptionsListen_ACancelOutlivedByItsListenLeavesTheReuseOfItsIDAlone(t *testing.T) {
	for _, kind := range listenRigKinds {
		t.Run(kind, func(t *testing.T) {
			rig := newListenRig(t, kind)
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
			rig.next(acknowledged, "L", "the first listen's acknowledgement")
			awaitClosed(t, established, "the first listen to be established")
			finishCancel, cancelled := rig.cancelHeld("L")

			end()
			awaitClosed(t, first, "the listen whose context ended to return")
			rig.listen("L")
			rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
			awaitClosed(t, established, "the listen reusing the id to be established")
			reuse := rig.filed("L")
			require.NotNil(t, reuse, "the listen reusing the id is not filed")

			finishCancel()
			awaitClosed(t, cancelled, "the cancel to return")
			require.Same(t, reuse, rig.filed("L"), "the cancel took the request reusing the id out")
			rig.reaches("L", "after the cancel went on")
		})
	}
}

// What a request does unless cancelled, it does while it is held: a cancel
// that comes between the check and the act waits for the act. The cancel
// here starts in that place, and what it must wait for is queued by the
// time it returns: the acknowledgement, or, on one of the server's own
// sessions, the list change resent to the recorded stream. The cancel must
// start between the two to tell: a check and an act that were two steps
// with this cancel before both would pass, and so would an act done once
// the request is let go, which no cancel here is started after.
func TestSubscriptionsListen_ACancelBetweenTheCheckAndTheActWaitsForTheAct(t *testing.T) {
	cases := []struct {
		name, kind string
		nth        int32 // the check the cancel starts in
		queued     int   // notifications queued once its act is done
	}{
		{"the acknowledgement, " + listenRigKinds[0], listenRigKinds[0], 1, 1},
		{"the acknowledgement, " + listenRigKinds[1], listenRigKinds[1], 1, 1},
		{"the resent list change, " + listenRigKinds[0], listenRigKinds[0], 3, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			kind := c.kind
			rig := newListenRig(t, kind)
			// A list change the listen has to resend: it comes once the
			// listen is acknowledged and before its stream is recorded.
			if c.nth == 3 {
				rig.srv.testHookListen = func(stage string) {
					if stage == "gap" {
						rig.srv.AddTool(mcp.NewTool("early"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							return mcp.NewToolResultText("ok"), nil
						})
					}
				}
			}
			var checks atomic.Int32
			var held, acknowledgedByThen atomic.Bool
			cancelled := make(chan struct{})
			testHookUnlessFired = func() {
				if checks.Add(1) == c.nth {
					func() {
						request := rig.filed("L")
						if request.mu.TryLock() {
							request.mu.Unlock()
						} else {
							held.Store(true)
						}
						go func() {
							defer close(cancelled)
							rig.cancel("L")
							acknowledgedByThen.Store(len(rig.notes) == c.queued)
						}()
					}()
				}
			}
			t.Cleanup(func() { testHookUnlessFired = nil })

			first := rig.listen("L")
			awaitClosed(t, cancelled, "the cancel to return")
			awaitClosed(t, first, "the cancelled listen to return")
			require.True(t, held.Load(), "the request was not held between its check and its act")
			require.True(t, acknowledgedByThen.Load(), "the cancel returned before what its request's check allowed was queued")
			rig.next(acknowledged, "L", "the acknowledgement")
			if c.queued == 2 {
				rig.next(toolsChanged, "L", "the list change resent")
			}
			rig.quiet("the cancelled listen")
			streams, _ := rig.session.SubscriptionStreams()
			require.Empty(t, streams, "the cancelled listen left a stream")
		})
	}
}

// A cancelled listen sends nothing more, a list change it would have resent
// neither: by then the stream on its id is that of the request reusing it.
func TestSubscriptionsListen_ACancelledListenResendsNoListChange(t *testing.T) {
	for _, kind := range listenRigKinds {
		t.Run(kind, func(t *testing.T) {
			rig := newListenRig(t, kind)
			hold, held, release := holdFirst(t)
			established := make(chan struct{}, 2)
			rig.srv.testHookListen = func(stage string) {
				switch stage {
				case "recorded":
					hold()
				case "established":
					established <- struct{}{}
				}
			}
			first := rig.listen("L")
			rig.next(acknowledged, "L", "the first listen's acknowledgement")
			awaitClosed(t, held, "the first listen to record its stream")
			// A list change the first listen would resend: it started after
			// the listen read the counts and before its stream's resend.
			rig.srv.AddTool(mcp.NewTool("early"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("ok"), nil
			})
			rig.next(toolsChanged, "L", "the list change on the first listen's stream")
			rig.cancel("L")

			rig.listen("L")
			rig.next(acknowledged, "L", "the acknowledgement of the listen reusing the id")
			awaitClosed(t, established, "the listen reusing the id to be established")
			rig.quiet("the listen reusing the id, whose list was read after the change")

			release()
			awaitClosed(t, first, "the cancelled listen to return")
			rig.quiet("the cancelled listen, once it went on")
			rig.reaches("L", "after the cancelled listen returned")
		})
	}
}

// A list change resent to a request's stream goes to the stream the request
// recorded: a later stream on its id is not sent it.
func TestSendToStream_ALaterStreamOnTheIDIsNotSentTheResend(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(true))
	session := NewInProcessSession("resend")
	session.Initialize()
	session.MarkModern()
	filter := mcp.SubscriptionFilter{ToolsListChanged: true}
	first, second := streamOf(session, "L", filter), streamOf(session, "L", filter)
	first.open()
	second.open()
	change := mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Method: toolsChanged}

	srv.sendToStream(session, "L", first.number, change)
	require.Empty(t, session.ClientNotifications(), "the stream that replaced the request's was sent its resend")

	srv.sendToStream(session, "L", second.number, change)
	require.Len(t, session.ClientNotifications(), 1, "the request's own stream was not sent its resend")
}
