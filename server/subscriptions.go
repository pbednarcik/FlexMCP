package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/pbednarcik/flexmcp/mcp"
)

// subscriptionsListenKey carries the JSON-RPC ID of the subscriptions/listen
// request that opened the current notification stream.
type subscriptionsListenKey struct{}

// WithSubscriptionID returns a context tagged with the JSON-RPC ID of the
// subscriptions/listen request that opened the current stream.
func WithSubscriptionID(ctx context.Context, id any) context.Context {
	return context.WithValue(ctx, subscriptionsListenKey{}, id)
}

// SubscriptionIDFromContext returns the JSON-RPC ID of the
// subscriptions/listen request that opened the current stream, or nil when the
// request is not a subscription stream.
func SubscriptionIDFromContext(ctx context.Context) any {
	return ctx.Value(subscriptionsListenKey{})
}

// SessionWithSubscriptionFilter is implemented by sessions that can record
// which notification types a client opted in to through subscriptions/listen.
//
// Protocol version 2026-07-28 makes every server-to-client notification
// opt-in: a server MUST NOT deliver a notification type the client did not
// explicitly request (SEP-2575).
//
// Implementations must be safe for concurrent use: the filter is written by
// the goroutine serving the subscriptions/listen request and read by the
// notification fan-out running on independent goroutines.
//
// It suits a session scoped to one subscriptions/listen stream whose own
// transport tags what it carries with the stream's id, as Streamable HTTP's
// does: the server learns neither that id nor the session's protocol
// version through it, so it delivers whatever the active filter admits
// untagged, and everything once no filter is active. A session that serves
// every request of one client for the life of the client, and so may hold
// several streams, must implement SessionWithSubscriptionStreams instead, as
// stdio and in-process sessions do: through it the server tags each copy and
// delivers nothing on the stateless revision without a stream that asked.
type SessionWithSubscriptionFilter interface {
	ClientSession
	// SetSubscriptionFilter records the notification types the client opted
	// in to. Passing the zero filter clears the subscription.
	SetSubscriptionFilter(filter mcp.SubscriptionFilter)
	// SubscriptionFilter returns the notification types the client opted in
	// to, and whether a subscription is currently active.
	SubscriptionFilter() (mcp.SubscriptionFilter, bool)
}

// SubscriptionStream is one subscriptions/listen stream a session holds: the
// listen request's id, which tags every notification delivered on it, and the
// notification types it opted in to.
type SubscriptionStream struct {
	ID     any
	Filter mcp.SubscriptionFilter
}

// SessionWithSubscriptionStreams is implemented by sessions that serve every
// request of one client over one channel for the life of the client, stdio
// and in-process, and can therefore hold several subscriptions/listen streams
// at once. A broadcast reaches such a client once per open stream whose
// filter admits it, tagged with that stream's id in _meta, and never
// otherwise; a client of the handshake era, which opens no stream, receives
// broadcasts unfiltered and untagged as its revision prescribes.
//
// Implementations must be safe for concurrent use: streams are opened and
// closed by the goroutines serving subscriptions/listen and read by the
// notification fan-out.
type SessionWithSubscriptionStreams interface {
	ClientSession
	// OpenSubscriptionStream records a stream and the types it opted in to.
	OpenSubscriptionStream(id any, filter mcp.SubscriptionFilter)
	// CloseSubscriptionStream forgets a stream.
	CloseSubscriptionStream(id any)
	// SubscriptionStreams returns the open streams and whether the session
	// has served a request of protocol version 2026-07-28 or later, from
	// which point broadcasts reach the client only through its streams.
	SubscriptionStreams() (streams []SubscriptionStream, modern bool)
	// MarkModern records that the session served a modern request.
	MarkModern()
}

// subscriptionStreams implements SessionWithSubscriptionStreams for the
// sessions that embed it; its zero value is ready to use.
type subscriptionStreams struct {
	mu      sync.RWMutex
	modern  bool
	streams map[any]listenStream
	opened  uint64 // streams opened so far; a stream's number tells it from a later one on its id
	// open holds the streams as a broadcast reads them. It is built again
	// whenever a stream opens or closes and never changed once built, so a
	// broadcast reads it without a copy.
	open []listenStream
}

// listenStream is one stream subscriptionStreams holds.
type listenStream struct {
	id     any
	number uint64 // see subscriptionStreams.opened
	filter mcp.SubscriptionFilter
	// tag is the _meta of a notification on the stream that carries none of
	// its own, on a session that encodes its notifications before any other
	// code sees them (see ownStreams): the stream's id alone. Every
	// such notification shares it, and nothing writes it.
	tag map[string]any
}

func (s *subscriptionStreams) OpenSubscriptionStream(id any, filter mcp.SubscriptionFilter) {
	s.openStream(id, filter)
}

// openStream records a stream and returns its number, which closeStream
// takes; 0 when none was recorded.
func (s *subscriptionStreams) openStream(id any, filter mcp.SubscriptionFilter) (number uint64) {
	// A JSON-RPC id is a number or a string; a malformed one that is not
	// comparable cannot key the map and opens no stream.
	if id == nil || !reflect.TypeOf(id).Comparable() {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.streams == nil {
		s.streams = make(map[any]listenStream)
	}
	s.opened++
	s.streams[id] = listenStream{id: id, number: s.opened, filter: filter, tag: map[string]any{mcp.MetaKeySubscriptionID: id}}
	s.open = slices.Collect(maps.Values(s.streams))
	return s.opened
}

func (s *subscriptionStreams) CloseSubscriptionStream(id any) {
	s.closeStream(id, 0)
}

// closeStream forgets the stream on id when it is the one openStream
// numbered so, and leaves a later stream on the id alone; number 0 forgets
// whichever stream is on id.
func (s *subscriptionStreams) closeStream(id any, number uint64) {
	if id == nil || !reflect.TypeOf(id).Comparable() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stream, ok := s.streams[id]
	if !ok || number != 0 && stream.number != number {
		return
	}
	delete(s.streams, id)
	s.open = slices.Collect(maps.Values(s.streams))
}

func (s *subscriptionStreams) SubscriptionStreams() ([]SubscriptionStream, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.open) == 0 {
		return nil, s.modern
	}
	streams := make([]SubscriptionStream, 0, len(s.open))
	for _, stream := range s.open {
		streams = append(streams, SubscriptionStream{ID: stream.id, Filter: stream.filter})
	}
	return streams, s.modern
}

// streamsToBroadcast returns what SubscriptionStreams does without copying
// the streams.
func (s *subscriptionStreams) streamsToBroadcast() ([]listenStream, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.open, s.modern
}

// ownStreams returns the streams of session when it is one of the server's
// own sessions, by its exact type: a type that embeds one has methods of its
// own, SubscriptionStreams among them, which a broadcast must call, so it
// does not qualify. shared reports whether the session encodes its
// notifications to bytes before any other code can see them, so that the
// notifications on one of its streams may share the stream's tag. The stdio
// session does: only StdioServer.writeLoop receives from its channel, and
// NotificationChannel hands out only the sending end. The in-process session
// does not: the transport hands each notification to the client's handler
// as it is, and ClientNotifications hands the receiving end to any caller,
// so a notification's _meta reaches user code, which may write it.
func ownStreams(session ClientSession) (streams *subscriptionStreams, shared, ok bool) {
	switch session := session.(type) {
	case *stdioSession:
		return &session.subscriptionStreams, true, true
	case *InProcessSession:
		return &session.subscriptionStreams, false, true
	}
	return nil, false, false
}

// tagged returns notification tagged for the stream. On a session that
// encodes its notifications at once (shared), one that carries no _meta of
// its own shares the stream's tag; any other gets a _meta of its own.
func (stream listenStream) tagged(notification mcp.JSONRPCNotification, shared bool) mcp.JSONRPCNotification {
	if shared && len(notification.Params.Meta) == 0 {
		notification.Params.Meta = stream.tag
		return notification
	}
	return tagSubscription(notification, stream.id)
}

func (s *subscriptionStreams) MarkModern() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modern = true
}

// tagSubscription tags a notification with the id of the subscriptions/listen
// stream that carries it, as every notification on a stream must be. The
// _meta map is copied, because a broadcast shares it with the copies sent to
// every other session.
func tagSubscription(notification mcp.JSONRPCNotification, id any) mcp.JSONRPCNotification {
	meta := make(map[string]any, len(notification.Params.Meta)+1)
	maps.Copy(meta, notification.Params.Meta)
	meta[mcp.MetaKeySubscriptionID] = id
	notification.Params.Meta = meta
	return notification
}

// handleSubscriptionsListen serves the subscriptions/listen RPC introduced in
// protocol version 2026-07-28 (SEP-2575).
//
// It replaces the standalone HTTP GET stream and the
// resources/subscribe and resources/unsubscribe RPCs with a single long-lived
// response stream. The server intersects the client's requested filter with
// its own capabilities, acknowledges the result, and then blocks, delivering
// notifications on the stream until the client cancels the request or
// disconnects.
func (s *MCPServer) handleSubscriptionsListen(
	ctx context.Context,
	id any,
	request mcp.SubscriptionsListenRequest,
) (*mcp.SubscriptionsListenResult, *requestError) {
	if id == nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INVALID_REQUEST,
			err:  errors.New("subscriptions/listen requires a request ID"),
		}
	}

	session := ClientSessionFromContext(ctx)
	if session == nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INTERNAL_ERROR,
			err:  errors.New("subscriptions/listen requires an active session"),
		}
	}

	// A client asking a server that serves Tasks for task status
	// notifications must declare the extension (Tasks.md row 22). A server
	// without Tasks leaves the request out of the acknowledgement, as any
	// other it cannot serve.
	if len(request.Params.Notifications.TaskIDs) > 0 && s.taskHandler != nil &&
		!ClientDeclaresExtension(ctx, mcp.ExtensionTasks) {
		required := mcp.ClientCapabilities{Extensions: map[string]any{mcp.ExtensionTasks: map[string]any{}}}
		return nil, handlerError(ctx, id, mcp.MissingRequiredClientCapabilityError{Required: required})
	}

	allowed := s.allowedSubscriptions(request.Params.Notifications)

	// Acknowledge the subscription so the client learns which of its requested
	// notification types were actually established. Every message on the
	// stream, including this one, is tagged with the subscription ID so the
	// client can correlate it. It is queued before the subscription is
	// recorded: nothing for the subscription precedes its acknowledgement
	// (Patterns.md row 15), and a broadcast reaches the subscription only
	// once it is recorded. A list change a broadcast missed the subscription
	// with meanwhile is sent once it is recorded; see listChangeCounts.
	//
	// A request cancelled already is neither acknowledged nor recorded:
	// nothing more is sent for it (Transports.md row 6). The cancel by
	// notification either precedes the acknowledgement, which is then not
	// sent, or follows it.
	inflight := requestInFlight(ctx)
	finished := s.listChanges.finishedNow()
	ack := mcp.JSONRPCNotification{
		JSONRPC: mcp.JSONRPC_VERSION,
		Method:  mcp.MethodNotificationSubscriptionsAcknowledged,
		Params: mcp.NotificationParams{
			Meta:             map[string]any{mcp.MetaKeySubscriptionID: id},
			AdditionalFields: map[string]any{"notifications": allowed},
		},
	}
	var err error
	var sent bool
	if _, _, own := ownStreams(session); own || inflight == nil {
		sent = unlessCancelled(ctx, inflight, func() { err = s.sendNotificationToSpecificClient(session, ack) })
	} else {
		sent, err = s.sendOutsideUnlessFired(ctx, inflight, session, ack)
	}
	if !sent {
		return listenResult(id), nil
	}
	if err != nil {
		return nil, &requestError{
			id:   id,
			code: mcp.INTERNAL_ERROR,
			err:  fmt.Errorf("sending subscriptions/acknowledged: %w", err),
		}
	}

	if s.testHookListen != nil {
		s.testHookListen("gap")
	}

	// Record the filter so notification fan-out can honour the opt-in: a
	// request's own session holds one filter, a long-lived session one
	// stream per listen request.
	if filtered, ok := session.(SessionWithSubscriptionFilter); ok {
		filtered.SetSubscriptionFilter(allowed)
		defer filtered.SetSubscriptionFilter(mcp.SubscriptionFilter{})
	}
	if streams, ok := session.(SessionWithSubscriptionStreams); ok {
		// The stream is recorded unless the request was cancelled meanwhile,
		// and closed by the cancel or by the request's return, whichever is
		// first: a request that took the id after the cancel has a stream of
		// its own by then, which this one must neither replace nor close.
		stream := streamOf(streams, id, allowed)
		switch {
		case stream.own != nil:
			// The later close of the two finds the stream gone: it is by
			// the stream's number.
			if !openStreamUnlessCancelled(ctx, inflight, stream.open, stream.close) {
				return listenResult(id), nil
			}
			defer stream.close()
		case inflight == nil:
			// Nothing cancels the request but its context.
			if ctx.Err() != nil {
				return listenResult(id), nil
			}
			stream.open()
			defer stream.close()
		default:
			outside := &outsideStream{owed: &s.streamsOwed, request: inflight, stream: stream, closed: make(chan struct{})}
			outside.free = func() { s.unfile(inflight) }
			if ctx.Err() != nil || !outside.begin() {
				return listenResult(id), nil
			}
			defer outside.close(true)
			stream.open()
			if !outside.recorded() {
				return listenResult(id), nil
			}
		}
		if s.testHookListen != nil {
			s.testHookListen("recorded")
		}
		// A list change missed is sent on the stream this request recorded
		// and no other, and not once the request is cancelled: the stream on
		// its id is then another request's, or soon is. On one of the
		// server's own sessions the cancel precedes the send or waits for
		// it. A session of another type is asked for its streams and its
		// channel while the request is not held, and each copy is queued
		// unless the request is cancelled; see resendOutsideUnlessFired. A
		// broadcast that read a session's streams before a cancel may still
		// deliver after it, on either kind of session: nothing here is
		// between a broadcast and its delivery.
		switch {
		case stream.own != nil:
			unlessCancelled(ctx, inflight, func() { s.resendListChanges(session, id, stream.number, allowed, finished) })
		case inflight == nil:
			if ctx.Err() == nil {
				s.resendListChanges(session, id, 0, allowed, finished)
			}
		default:
			s.resendOutsideUnlessFired(ctx, inflight, streams, id, allowed, finished)
		}
	} else {
		s.resendListChanges(session, id, 0, allowed, finished)
	}
	if s.testHookListen != nil {
		s.testHookListen("established")
	}

	// Hold the stream open for as long as anything was subscribed. When the
	// filter is empty there is nothing to deliver, so close immediately.
	if !allowed.IsEmpty() {
		<-ctx.Done()
	}
	if s.testHookListen != nil {
		s.testHookListen("ended")
	}

	return listenResult(id), nil
}

// listenResult is the result of a subscriptions/listen request that is over.
func listenResult(id any) *mcp.SubscriptionsListenResult {
	result := &mcp.SubscriptionsListenResult{}
	meta := result.EnsureResultMeta()
	meta.SetSubscriptionID(id)
	return result
}

// unlessCancelled runs act and reports true unless the request's context
// has ended: act then does not run. For a request filed for cancellation,
// inflight its entry, a cancel by notification either precedes act or waits
// for it.
func unlessCancelled(ctx context.Context, inflight *inflightRequest, act func()) bool {
	if ctx.Err() != nil {
		return false
	}
	if inflight == nil {
		act()
		return true
	}
	return inflight.unlessFired(act)
}

// sendOutsideUnlessFired is sendNotificationToSpecificClient unless the
// request is cancelled, for a filed request on a session of a type that is
// not the server's own. The session's methods are called while the request
// is not held; only the queueing, which cannot block, is done unless fired.
func (s *MCPServer) sendOutsideUnlessFired(ctx context.Context, inflight *inflightRequest, session ClientSession, notification mcp.JSONRPCNotification) (sent bool, err error) {
	if ctx.Err() != nil {
		return false, nil
	}
	if upgraded, ok := session.(SessionWithStreamableHTTPConfig); ok {
		upgraded.UpgradeToSSEWhenReceiveNotification()
	}
	channel := session.NotificationChannel()
	blocked := false
	if !inflight.unlessFired(func() {
		select {
		case channel <- notification:
		default:
			blocked = true
		}
	}) {
		return false, nil
	}
	if blocked {
		s.reportBlocked(context.Background(), session.SessionID(), notification.Method)
		return true, ErrNotificationChannelBlocked
	}
	return true, nil
}

// resendOutsideUnlessFired is resendListChanges for the stream id of a filed
// request on a session of a type that is not the server's own. The session
// is asked for its streams, and by sendOutsideUnlessFired for its channel,
// while the request is not held; each copy is queued unless the request is
// cancelled. So nothing of this request is sent once a later one may have a
// stream on the id: streams read before the cancel hold none of a later
// request, whose id was not free yet, and what is read after it is not sent.
// A stream is sent what its own filter admits and no more.
func (s *MCPServer) resendOutsideUnlessFired(ctx context.Context, inflight *inflightRequest, session SessionWithSubscriptionStreams, id any, filter mcp.SubscriptionFilter, finished [len(listChangeMethods)]uint64) {
	for i, method := range listChangeMethods {
		if !filterAllows(filter, method) || s.listChanges[i].started.Load() <= finished[i] {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		notification := mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Method: method}
		open, modern := session.SubscriptionStreams()
		if !modern {
			// Sent as a broadcast reaches the session: it tells no streams apart.
			if inflight.unlessFired(func() {}) {
				s.broadcastToSession(session, notification)
			}
			continue
		}
		for _, stream := range open {
			if stream.ID != id || !filterAllows(stream.Filter, method) {
				continue
			}
			if sent, _ := s.sendOutsideUnlessFired(ctx, inflight, session, tagSubscription(notification, stream.ID)); !sent {
				return
			}
		}
	}
}

// openStreamUnlessCancelled is unlessCancelled for recording a stream on one
// of the server's own sessions: a cancel by notification that follows closes
// the stream before the notification is answered. The request's return would
// close it too late: a broadcast between the cancel and the request's
// goroutine waking would still go out tagged with the stream's id.
func openStreamUnlessCancelled(ctx context.Context, inflight *inflightRequest, open, closeStream func()) bool {
	if ctx.Err() != nil {
		return false
	}
	if inflight == nil {
		open()
		return true
	}
	return inflight.openUnlessFired(open, closeStream)
}

// outsideStream is the stream of a filed listen request on a session of a
// type that is not the server's own. Such a session's code may block, or
// hand the server the request's own cancel from inside any of its methods,
// so none of it runs while the request is held, nor under any lock a cancel
// takes: the stream is opened and closed with nothing held.
//
// The request is noted in owed instead, from before its stream is opened
// until the stream is closed. A cancel that finds it there did not wait for
// the close and leaves the request's id taken (see cancelInflight), so that
// no later request on the id has a stream for that close, which is by id,
// to take. The id of a cancelled request is freed here, right after the
// close and no later; one that was not cancelled keeps its id to its
// return, as any request does.
type outsideStream struct {
	owed    *sync.Map
	request *inflightRequest
	stream  *requestStream
	free    func() // gives up the request's id, if it is still the request's; see unfile

	mu      sync.Mutex    // never held across the session's code
	closing bool          // a close has begun
	closed  chan struct{} // closed once the stream is
}

// begin notes the request as owing a close and reports true, unless it is
// cancelled. The note and the check are one step; no test tells that from
// a note written before the check, which would outlive a request cancelled
// just then.
func (o *outsideStream) begin() bool {
	return o.request.unlessFired(func() { o.owed.Store(o.request, struct{}{}) })
}

// recorded makes a cancel that follows close the stream first, and reports
// true, unless the request was cancelled while the stream was opened: the
// request then closes it itself, as it returns.
func (o *outsideStream) recorded() bool {
	return o.request.unlessFired(func() { o.request.closeFirst(func() { o.close(false) }) })
}

// close closes the stream, once. A caller that finds a close begun returns
// at once, or with wait once that close is done: the request's return
// waits, since its id is free after it; a cancel does not, since it may be
// the session's own code, inside that very close, that sent it.
func (o *outsideStream) close(wait bool) {
	o.mu.Lock()
	if o.closing {
		o.mu.Unlock()
		if wait {
			<-o.closed
		}
		return
	}
	o.closing = true
	o.mu.Unlock()
	defer close(o.closed)
	defer func() {
		// Once the stream is closed, not before, and also when the
		// session's close panics.
		o.owed.Delete(o.request)
		if o.request.fired() {
			o.free()
		}
	}()
	o.stream.close()
}

// requestStream is the stream of one listen request on its session. On one
// of the server's own sessions it is told from a later stream on its id by
// its number, and forgotten only while it is still the one recorded; a
// session of another type is asked by id, as its interface has it.
type requestStream struct {
	streams SessionWithSubscriptionStreams
	own     *subscriptionStreams // nil on a session of another type
	id      any
	filter  mcp.SubscriptionFilter
	number  uint64 // of the stream recorded on an own session, 0 for none
}

// streamOf returns the stream of the listen request id on streams, not yet
// recorded.
func streamOf(streams SessionWithSubscriptionStreams, id any, filter mcp.SubscriptionFilter) *requestStream {
	own, _, _ := ownStreams(streams)
	return &requestStream{streams: streams, own: own, id: id, filter: filter}
}

func (r *requestStream) open() {
	if r.own == nil {
		r.streams.OpenSubscriptionStream(r.id, r.filter)
		return
	}
	r.number = r.own.openStream(r.id, r.filter)
}

func (r *requestStream) close() {
	switch {
	case r.own == nil:
		r.streams.CloseSubscriptionStream(r.id)
	case r.number != 0:
		r.own.closeStream(r.id, r.number)
	}
}

// listChangeMethods are the notifications a subscriptions/listen stream
// carries: the list changes, in the order listChangeCounts keeps them.
var listChangeMethods = [...]string{
	mcp.MethodNotificationToolsListChanged,
	mcp.MethodNotificationPromptsListChanged,
	mcp.MethodNotificationResourcesListChanged,
}

// listChangeCounts counts, for each list change, the broadcasts that have
// started reading the sessions and those that have finished with them.
//
// subscriptions/listen queues a stream's acknowledgement before it records
// the stream, so that nothing precedes the acknowledgement, and a broadcast
// that reads the sessions between the two misses the stream. So that no such
// change is lost, the handler reads F, how many broadcasts of each list
// change have finished, before it queues the acknowledgement, and S, how
// many have started, once the stream is recorded, and sends the stream a
// list change of each type it subscribed to whose S exceeds its F. A
// broadcast that finished before F was read preceded the acknowledgement,
// and one that started after S was read finds the stream recorded. Any other
// started before S was read and had not finished when F was read: it is
// counted in S and not in F, while every broadcast counted in F started
// before it and is counted in S, so S > F. One counter read twice would not
// do: a broadcast counted before the first read, or after the second, can
// still read the sessions between the two. A list change a broadcast did
// deliver to the new stream may arrive on it twice; it only asks the client
// to list again. The other streams of the session are not sent it again.
type listChangeCounts [len(listChangeMethods)]listChangeCount

// listChangeCount is listChangeCounts' count of one list change.
type listChangeCount struct {
	started, finished atomic.Uint64
}

// of returns the counts of method, nil for a method that is no list change.
func (c *listChangeCounts) of(method string) *listChangeCount {
	for i, listChange := range listChangeMethods {
		if method == listChange {
			return &c[i]
		}
	}
	return nil
}

// finishedNow returns how many broadcasts of each list change have finished.
func (c *listChangeCounts) finishedNow() (finished [len(listChangeMethods)]uint64) {
	for i := range c {
		finished[i] = c[i].finished.Load()
	}
	return finished
}

// resendListChanges sends the stream id on session, subscribing to filter
// and now recorded, a list change of each type filter admits that a
// broadcast started since finished was read may have missed it with. Only
// that stream is sent it: a stream recorded before the broadcast read the
// sessions received it, and one recorded after sends its own. number is as
// sendToStream takes it.
func (s *MCPServer) resendListChanges(session ClientSession, id any, number uint64, filter mcp.SubscriptionFilter, finished [len(listChangeMethods)]uint64) {
	for i, method := range listChangeMethods {
		if filterAllows(filter, method) && s.listChanges[i].started.Load() > finished[i] {
			s.sendToStream(session, id, number, mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Method: method})
		}
	}
}

// sendToStream queues notification, as a broadcast does, on the stream id of
// session alone, tagged with its id, and nothing when the stream is no
// longer open. On one of the server's own sessions number, when not 0, names
// the stream as it was recorded: a later stream on the id is not sent it. A
// session that holds no streams of protocol version 2026-07-28 is sent it as
// a broadcast reaches it.
func (s *MCPServer) sendToStream(session ClientSession, id any, number uint64, notification mcp.JSONRPCNotification) {
	if streams, shared, ok := ownStreams(session); ok {
		if open, modern := streams.streamsToBroadcast(); modern {
			if s.testHookSendToStream != nil {
				s.testHookSendToStream()
			}
			for _, stream := range open {
				if stream.id == id && (number == 0 || stream.number == number) {
					s.deliverBroadcast(session, stream.tagged(notification, shared))
				}
			}
			return
		}
	} else if streams, ok := session.(SessionWithSubscriptionStreams); ok {
		if open, modern := streams.SubscriptionStreams(); modern {
			for _, stream := range open {
				if stream.ID == id && filterAllows(stream.Filter, notification.Method) {
					s.deliverBroadcast(session, tagSubscription(notification, stream.ID))
				}
			}
			return
		}
	}
	s.broadcastToSession(session, notification)
}

// registerListenSession makes a session serving a subscriptions/listen stream
// reachable by the notifications the server broadcasts. It is for transports
// that serve each request with an ephemeral session they never register, such
// as Streamable HTTP. It fires no session hooks, because the
// session is not a client session in its own right.
func (s *MCPServer) registerListenSession(session ClientSession) {
	s.listenSessions.Store(session, struct{}{})
}

// unregisterListenSession undoes registerListenSession.
func (s *MCPServer) unregisterListenSession(session ClientSession) {
	s.listenSessions.Delete(session)
}

// allowedSubscriptions intersects the notification types a client asked for
// with the capabilities this server actually advertises. The server MUST NOT
// establish a subscription it cannot serve: resourceSubscriptions are never
// granted, because nothing emits notifications/resources/updated yet, nor
// taskIds, because nothing sends notifications/tasks.
func (s *MCPServer) allowedSubscriptions(want mcp.SubscriptionFilter) mcp.SubscriptionFilter {
	s.capabilitiesMu.RLock()
	defer s.capabilitiesMu.RUnlock()

	var allowed mcp.SubscriptionFilter
	if want.ToolsListChanged && s.capabilities.tools != nil && s.capabilities.tools.listChanged {
		allowed.ToolsListChanged = true
	}
	if want.PromptsListChanged && s.capabilities.prompts != nil && s.capabilities.prompts.listChanged {
		allowed.PromptsListChanged = true
	}
	if want.ResourcesListChanged && s.capabilities.resources != nil && s.capabilities.resources.listChanged {
		allowed.ResourcesListChanged = true
	}
	return allowed
}

// subscriptionAllowsNotification reports whether a session that opted in
// through subscriptions/listen should receive the given notification method.
//
// A session not serving a subscription stream is unaffected: a request's own
// session in either era, or a handshake-era stdio or in-process session,
// where notifications are not opt-in.
func subscriptionAllowsNotification(session ClientSession, method string) bool {
	filtered, ok := session.(SessionWithSubscriptionFilter)
	if !ok {
		return true
	}
	filter, active := filtered.SubscriptionFilter()
	if !active {
		return true
	}
	return filterAllows(filter, method)
}

// filterAllows reports whether a subscriptions/listen filter admits the given
// notification method.
func filterAllows(filter mcp.SubscriptionFilter, method string) bool {
	switch method {
	case mcp.MethodNotificationToolsListChanged:
		return filter.ToolsListChanged
	case mcp.MethodNotificationPromptsListChanged:
		return filter.PromptsListChanged
	case mcp.MethodNotificationResourcesListChanged:
		return filter.ResourcesListChanged
	default:
		// Opt-in is absolute: a server MUST NOT deliver a notification type
		// the client did not request. Anything outside the filter's
		// vocabulary - a custom broadcast, or an extension's notifications -
		// therefore stays off the subscription stream. An extension that
		// defines its own notifications negotiates them through its own
		// capability and needs its own delivery path.
		//
		// notifications/resources/updated is unaffected: it is fanned out per
		// subscribed URI through SessionWithResourceSubscriptions rather than
		// broadcast.
		return false
	}
}
