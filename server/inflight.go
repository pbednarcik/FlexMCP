package server

import (
	"context"
	"sync"

	"github.com/pbednarcik/flexmcp/mcp"
)

// inflightID keys a request in flight: its session and its JSON-RPC id, the
// id with its type, so the string "7" and the integer 7 are two requests. A
// struct, not a string joined from the two: a session ID may hold any
// character without colliding with another session's, and no string is
// built per request.
type inflightID struct {
	session string
	id      string
}

// inflightRequest is a request in flight, filed under its inflightID. Its
// cancel may be added to while it runs (openUnlessFired), so the entry is
// what is filed, not the func: the request's deferred removal takes out its
// own entry and no other, which leaves a request that reused the id after a
// cancel filed (CompareAndDelete).
type inflightRequest struct {
	mu     sync.Mutex
	cancel context.CancelFunc // nil once the cancel by notification ran
}

// fire cancels the request. Whatever the request does unlessFired has been
// done whole by then, or is never done.
func (r *inflightRequest) fire() {
	r.mu.Lock()
	cancel := r.cancel
	r.cancel = nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// fired reports whether the cancel by notification ran.
func (r *inflightRequest) fired() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancel == nil
}

// end ends the request's context, which a cancel by notification has done
// already if one ran.
func (r *inflightRequest) end() {
	r.mu.Lock()
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// testHookUnlessFired, nil outside tests, runs in unlessFired between the
// check and act.
var testHookUnlessFired func()

// unlessFired runs act and reports true, unless the request was cancelled
// by notification: act then does not run. A cancel waits for act, which
// must not block, nor call into a session of a type that is not the
// server's own: such code may wait on the cancel, or hand it to the server
// from where it stands, and either would wait here for good.
func (r *inflightRequest) unlessFired(act func()) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel == nil {
		return false
	}
	if testHookUnlessFired != nil {
		testHookUnlessFired()
	}
	act()
	return true
}

// openUnlessFired runs open and makes the cancel run closeIt first, as one
// step a cancel either precedes, and then nothing is opened, or follows, and
// then closes what was opened before anything else is served.
func (r *inflightRequest) openUnlessFired(open, closeIt func()) bool {
	return r.unlessFired(func() {
		open()
		r.closeFirst(closeIt)
	})
}

// closeFirst makes the cancel run closeIt before it ends the request's
// context, which it ends also when closeIt panics or ends its goroutine:
// closeIt may be a session's code. The caller holds the request, not yet
// cancelled.
func (r *inflightRequest) closeFirst(closeIt func()) {
	cancel := r.cancel
	r.cancel = func() {
		defer cancel()
		closeIt()
	}
}

// inflightRequestKey is the context key of the request's own entry.
type inflightRequestKey struct{}

// requestInFlight returns the entry the request ctx serves is filed as, or
// nil for a request that is not filed: its own, never that of a request
// which took its id since.
func requestInFlight(ctx context.Context) *inflightRequest {
	request, _ := ctx.Value(inflightRequestKey{}).(*inflightRequest)
	return request
}

// filedRequest is a request its transport filed before handing it to the
// core, and the context the core serves it in: one whose reader goes on to the
// next message before the request's handler runs files it there, so that a
// cancel which follows the request at once finds it. The core files no
// request that arrives in one, which it tells by the context's type alone: a
// handler's own call into the core, in a context made from this one, is
// filed by the core as any other.
type filedRequest struct {
	context.Context
	inflightRequest
	key inflightID
}

// fileRequest files the request on id under ctx's session. It returns nil
// when there is no session scope to file under or the key is taken: the
// request is then served in ctx, and the core files or refuses it itself.
func (s *MCPServer) fileRequest(ctx context.Context, id any) *filedRequest {
	key, ok := inflightKey(ctx, id)
	if !ok {
		return nil
	}
	filed := &filedRequest{key: key}
	filed.Context, filed.cancel = context.WithCancel(ctx)
	if _, taken := s.inflightCancels.LoadOrStore(key, &filed.inflightRequest); taken {
		filed.end()
		return nil
	}
	return filed
}

// releaseRequest ends a filed request's context and removes its entry, and
// no other: a request that took the id after a cancel stays filed. A nil
// filed is one that was never filed.
func (s *MCPServer) releaseRequest(filed *filedRequest) {
	if filed == nil {
		return
	}
	filed.end()
	s.inflightCancels.CompareAndDelete(filed.key, &filed.inflightRequest)
}

// inflightKey returns the key a request is filed under, scoped to its
// session so one client cannot cancel another's request. A session with no
// ID, a modern HTTP request's ephemeral one, has no scope to offer: ok is
// false, and closing the request's stream is its cancel.
func inflightKey(ctx context.Context, requestID any) (key inflightID, ok bool) {
	id := mcp.NewRequestId(requestID).String()
	if session := ClientSessionFromContext(ctx); session != nil {
		if session.SessionID() == "" {
			return inflightID{}, false
		}
		return inflightID{session: session.SessionID(), id: id}, true
	}
	return inflightID{id: id}, true
}
