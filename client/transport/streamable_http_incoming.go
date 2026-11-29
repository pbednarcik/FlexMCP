package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

func (c *StreamableHTTP) listenForever(ctx context.Context, adopted string) {
	c.logger.Info("listening to server forever")
	// openedOn is the last session the stream opened on, or the adopted one.
	openedOn := adopted
	for {
		// No per-connection timeout - persistent SSE connections are meant to
		// stay open indefinitely:
		// 1. The SSE connection itself will detect disconnections via the underlying HTTP transport
		// 2. Network-level timeouts and keep-alives handle connection health
		// 3. Context cancellation (user-initiated or system shutdown) provides clean shutdown
		// Each connection has its own context, which a new session cancels so
		// that the stream follows it. While the session has ended, listenOn
		// waits for the caller to start a new one.
		connCtx, cancelConn := context.WithCancel(ctx)
		session, ok := c.listenOn(ctx, cancelConn)
		if !ok {
			cancelConn()
			return
		}
		opened, err := c.createGETConnectionToServer(connCtx)
		c.listenDone()
		moved := connCtx.Err() != nil
		cancelConn()
		if opened {
			openedOn = session
		}
		if errors.Is(err, ErrGetMethodNotAllowed) {
			// server does not support listening
			c.logger.Error("server does not support listening")
			return
		}
		if errors.Is(err, ErrRedirectLeavesOrigin) {
			// The server sends the stream off its origin, and would on every
			// retry, each refused the same way.
			c.logger.Error("server redirects the stream off its origin, stopping listener", "err", err)
			return
		}
		if errors.Is(err, ErrSessionTerminated) {
			// The server answered 404, or the session ended before the GET went
			// out. If the stream worked on the session, or it was adopted, the
			// server has forgotten it (restarted, or the session expired): listen
			// again once the caller starts a new session. If the stream never
			// opened on a session of this transport's that is still current, the
			// server doesn't offer the stream (it should answer 405), so stop.
			if session == openedOn {
				c.endSession(session)
			}
			if current, ended := c.currentSession(); !ended && current == session {
				c.logger.Error("session terminated, stopping listener", "err", err)
				return
			}
			c.logger.Info("session terminated, listening again after re-initialization", "err", err)
			continue
		}

		select {
		case <-ctx.Done():
			return
		default:
		}
		if moved {
			// A new session started.
			continue
		}

		if err != nil {
			c.logger.Error("failed to listen to server. retry in 1 second", "err", err)
		}

		// Use context-aware sleep
		select {
		case <-time.After(c.retryInterval):
		case <-ctx.Done():
			return
		}
	}
}

var (
	// ErrSessionTerminated indicates the server no longer recognizes the current session.
	ErrSessionTerminated   = errors.New("session terminated (404). need to re-initialize")
	ErrGetMethodNotAllowed = errors.New("GET method not allowed")
	ErrUnauthorized        = errors.New("unauthorized (401)")
	ErrLegacySSEServer     = errors.New("server returned 4xx for initialize POST, likely a legacy SSE server")

	retryInterval = 1 * time.Second // a variable is convenient for testing
)

// maxServerRequestsInFlight bounds the server requests a transport serves at
// once, before protocol version 2026-07-28; one past it is refused.
const maxServerRequestsInFlight = 8

// serverAnswerTimeout bounds the POST of an answer to a server message as a
// handler is bounded: a server that never reads the answer holds the request's
// slot, or the answers queued behind it (answerBesideReader), no longer.
const serverAnswerTimeout = 30 * time.Second

// maxReaderAnswersQueued bounds the answers a stream's reader owes the server
// and has queued for the stream's answer sender (answerBesideReader).
const maxReaderAnswersQueued = 8

// maxLingeringSenders bounds, as a bound on resources, the answer senders a
// transport runs past their streams' end to post what they still owe: a
// server that takes no answer would cost a POST and a goroutine more per
// ended stream. Each lives up to (maxReaderAnswersQueued+1) x answerTimeout;
// a live stream's sender is bounded by the client's own requests.
//
// A cut spares a POST whose response has begun, as many again (cutPost), and
// holds the reader of one cut before its response (holdCutReader): else a
// cancel net/http sees after pooling the HTTP/1 connection of a response with
// no body fails its next request with the cut's cause. So can a cut past the
// spared bound and other cancels (answerTimeout, a caller's, Close's own),
// with http.DefaultTransport for any request of the process; and any cancel,
// a cut too, of a request that took such a connection from the pool before
// its response was handed over fails the request of that response.
const maxLingeringSenders = 64

// closeAnswersTimeout bounds Close's wait for the answers queued before it
// (awaitReaderAnswers): a server takes an answer at once.
const closeAnswersTimeout = time.Second

// createGETConnectionToServer opens the GET stream and reads it until it
// ends. opened reports whether the server accepted the stream.
func (c *StreamableHTTP) createGETConnectionToServer(ctx context.Context) (opened bool, err error) {
	// The connection gets a context of its own, ended before the body is
	// closed to prevent HTTP/2 drain hangs, as in SendRequest.
	ctx, cancel := context.WithCancel(ctx)
	resp, session, err := c.sendHTTP(ctx, http.MethodGet, nil, "text/event-stream", nil, false, nil, nil)
	if err != nil {
		releaseResponse(cancel, resp)
		return false, fmt.Errorf("failed to send request: %w", err)
	}
	release := releaseResponse
	defer func() { release(cancel, resp) }()

	// Check if we got an error response
	if resp.StatusCode == http.StatusMethodNotAllowed {
		return false, ErrGetMethodNotAllowed
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		body, _ := readErrorBody(resp.Body)
		return false, fmt.Errorf("request failed with status %d: %s", resp.StatusCode, body)
	}

	// handle SSE response. Parse the media type to tolerate parameters such as
	// "text/event-stream; charset=utf-8" (same handling as SendRequest).
	if mediaTypeOf(resp.Header.Get("Content-Type")) != "text/event-stream" {
		return false, fmt.Errorf("unexpected content type: %s", resp.Header.Get("Content-Type"))
	}

	// When ignoreResponse is true, the function will never return expect context is done.
	// NOTICE: Due to the ambiguity of the specification, other SDKs may use the GET connection to transfer the response
	// messages. To be more compatible, we should handle this response, however, as the transport layer is message-based,
	// currently, there is no convenient way to handle this response.
	// So we ignore the response here. It's not a bug, but may be not compatible with other SDKs.
	release = releaseUnread
	_, err = c.handleSSEResponse(ctx, resp.Body, nil, session)
	if err != nil {
		return true, fmt.Errorf("failed to handle SSE response: %w", err)
	}

	return true, nil
}

// serverStream is what a stream's reader keeps, and only it touches: the
// session its messages are owed under, the one its request went out under,
// its context's done, the sender of the answers it owes itself, started on
// the first, and whether it has ended. A server numbers its requests per
// session, so an answer under another would answer some other request.
type serverStream struct {
	session string
	done    <-chan struct{}
	sender  *answerSender
	ended   bool
}

// answerSender posts one stream's answers, up to maxReaderAnswersQueued
// queued, on ctx, a child of answering. owed counts those queued and not yet
// posted. state is senderLive, senderLingering while it outlives its stream
// in a slot of lingerSlots, then senderDone.
type answerSender struct {
	c       *StreamableHTTP
	answers chan *JSONRPCResponse
	owed    atomic.Int32
	state   atomic.Int32
	ctx     context.Context
	cancel  context.CancelCauseFunc
}

const (
	senderLive int32 = iota
	senderLingering
	senderDone
)

// openStream is a stream on ctx owed under the current session.
func (c *StreamableHTTP) openStream(ctx context.Context) serverStream {
	session, _ := c.sessionID.Load().(string)
	return serverStream{session: session, done: ctx.Done()}
}

// handleIncomingRequest serves a request the server sent on no stream of the
// transport's, owed under the current session.
func (c *StreamableHTTP) handleIncomingRequest(ctx context.Context, request JSONRPCRequest) {
	stream := c.openStream(ctx)
	defer stream.endStream()
	c.serveRequest(ctx, request, &stream)
}

// serveRequest serves a request the server sent on stream.
func (c *StreamableHTTP) serveRequest(ctx context.Context, request JSONRPCRequest, stream *serverStream) {
	session := stream.session
	c.requestMu.RLock()
	handler := c.requestHandler
	c.requestMu.RUnlock()

	if handler == nil {
		c.logger.Error("received request from server but no handler set", "method", request.Method)
		// Send method not found error
		errorResponse := NewJSONRPCErrorResponse(
			request.ID,
			mcp.METHOD_NOT_FOUND,
			fmt.Sprintf("no handler configured for method: %s", request.Method),
			nil,
		)
		c.answerBesideReader(stream, errorResponse)
		return
	}

	// A server may write requests as fast as it likes, and each holds a
	// handler for up to 30 seconds and an answering POST for as long, so only
	// maxServerRequestsInFlight are served at once. One past them is refused
	// at once, never waited for: the stream's reader must not wait for a
	// handler, since the answer a handler waits for may come on a stream
	// read the same way, behind a server request of its own.
	if c.serverRequests.Add(1) > maxServerRequestsInFlight {
		c.serverRequests.Add(-1)
		c.logger.Error("too many server requests in flight, refusing one", "method", request.Method)
		c.answerBesideReader(stream, NewJSONRPCErrorResponse(request.ID, mcp.INTERNAL_ERROR,
			"client busy: too many server requests in flight, retry later", nil))
		return
	}

	// The request is served beside the stream's reader, which reads on.
	go func() {
		// The slot is held until the answer is sent.
		defer c.serverRequests.Add(-1)
		defer func() {
			if r := recover(); r != nil {
				c.logger.Error("panic handling server request", "method", request.Method, "panic", r)
				// Attempt to send an internal error response so the server doesn't hang.
				// Use a nested recover to prevent sendResponseToServer from propagating
				// a secondary panic (e.g., nil serverURL during shutdown).
				func() {
					defer func() {
						if r2 := recover(); r2 != nil {
							c.logger.Error("failed to send error response after panic", "err", r2)
						}
					}()
					errorResponse := NewJSONRPCErrorResponse(
						request.ID,
						mcp.INTERNAL_ERROR,
						fmt.Sprintf("internal error: panic in request handler: %v", r),
						nil,
					)
					c.answerServer(ctx, errorResponse, session)
				}()
			}
		}()
		// Create a new context with timeout for request handling, respecting parent context
		requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		response, err := handler(requestCtx, request)
		if err != nil {
			c.logger.Error("error handling request", "method", request.Method, "err", err)

			// Determine appropriate JSON-RPC error code based on error type
			var errorCode int
			var errorMessage string

			// Check for specific sampling-related errors
			if errors.Is(err, context.Canceled) {
				errorCode = mcp.REQUEST_INTERRUPTED
				errorMessage = "request was cancelled"
			} else if errors.Is(err, context.DeadlineExceeded) {
				errorCode = mcp.REQUEST_INTERRUPTED
				errorMessage = "request timed out"
			} else {
				// Generic error cases
				errorCode = handlerErrorCode(err)
				switch request.Method {
				case string(mcp.MethodSamplingCreateMessage):
					errorMessage = fmt.Sprintf("sampling request failed: %v", err)
				default:
					errorMessage = err.Error()
				}
			}

			c.answerServer(ctx, NewJSONRPCErrorResponse(request.ID, errorCode, errorMessage, nil), session)
			return
		}

		if response != nil {
			c.answerServer(ctx, response, session)
		}
	}()
}

// answerServer sends the client's answer to a server message read under
// session. It is owed even once ctx, the carrying stream's context, has ended,
// or a handler's own time ran out: a message read is dispatched after its
// stream's end, and a handler may outlast it. So it goes on a context of its
// own, bounded by answerTimeout; Close still abandons it.
func (c *StreamableHTTP) answerServer(ctx context.Context, response *JSONRPCResponse, session string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.answerTimeout)
	defer cancel()
	c.sendAnswer(ctx, response, session)
}

// answerBesideReader hands an answer the stream's reader owes the server, one
// it makes without a handler, to the stream's answer sender, and the reader
// reads on: a server slow to take the POST would otherwise hold the stream
// for up to answerTimeout. Each stream has a sender of its own, which posts
// its answers in the order read, each for answerTimeout at most, and past the
// stream's end (answerServer): a ping MUST be answered. With the queue full
// (maxReaderAnswersQueued), the reader waits for room until Close or its
// stream's context ends, which ends the stream (endStream). Close posts those
// queued by then (awaitReaderAnswers); then, or once the stream has ended,
// nothing more is queued, and each answer dropped is logged (outside queueMu:
// the logger may call Close), so Close posts a prefix of what was read, less
// the POSTs that failed, each logged.
func (c *StreamableHTTP) answerBesideReader(stream *serverStream, response *JSONRPCResponse) {
	switch queued, ended := c.queueAnswer(stream, response); {
	case ended:
		c.logger.Error("dropping an answer not queued before its stream ended", "id", response.ID.String())
	case !queued:
		c.dropAtClose(response)
	}
}

// queueAnswer queues response for stream's sender under queueMu.RLock,
// unless Close has begun or (ended) the stream has; each wait watches closed.
func (c *StreamableHTTP) queueAnswer(stream *serverStream, response *JSONRPCResponse) (queued, ended bool) {
	c.queueMu.RLock()
	defer c.queueMu.RUnlock()
	select {
	case <-c.closed:
		return false, false
	default:
	}
	if stream.ended {
		return false, true
	}
	if stream.sender == nil {
		sender := c.newAnswerSender()
		if !c.startAnswerSender(sender, stream.session) {
			return false, false
		}
		stream.sender = sender
	}
	stream.sender.owed.Add(1)
	select {
	case stream.sender.answers <- response:
		return true, false
	default:
	}
	select {
	case stream.sender.answers <- response:
		return true, false
	case <-c.closed:
		stream.sender.owed.Add(-1)
		return false, false
	case <-stream.done:
		stream.sender.owed.Add(-1)
		stream.endStream()
		return false, true
	}
}

// dropAtClose logs an answer a reader could not queue before Close began.
func (c *StreamableHTTP) dropAtClose(response *JSONRPCResponse) {
	c.logger.Error("dropping an answer not queued before Close", "id", response.ID.String())
}

func (c *StreamableHTTP) newAnswerSender() *answerSender {
	s := &answerSender{c: c, answers: make(chan *JSONRPCResponse, maxReaderAnswersQueued)}
	s.ctx, s.cancel = context.WithCancelCause(c.answering)
	return s
}

// startAnswerSender starts s, the sender of a stream's answers owed under
// session, unless Close waits for the senders already (awaitReaderAnswers).
func (c *StreamableHTTP) startAnswerSender(s *answerSender, session string) bool {
	c.sendersMu.Lock()
	defer c.sendersMu.Unlock()
	if c.sendersClosed {
		s.cancel(nil)
		return false
	}
	c.senders.Go(func() { c.sendReaderAnswers(s, session) })
	return true
}

// errTooManyLingering ends the sender of a stream that ended with answers
// owed while maxLingeringSenders senders of ended streams post theirs.
var errTooManyLingering = errors.New("too many senders of ended streams")

// sendReaderAnswers posts a stream's answers, owed under session, in order
// until its stream ends, or until none is left once Close has drained the
// readers. Once s.ctx ends, past Close's bound or as endStream found no slot
// free, the POST in flight is cut (cutPost), and it logs and drops those left,
// the cut one unconfirmed. A header function's runtime.Goexit on a sender
// ends it while its stream is live, losing what the reader queued, unlogged,
// and holding the reader until Close or the stream's context ends.
func (c *StreamableHTTP) sendReaderAnswers(s *answerSender, session string) {
	defer func() {
		s.cancel(nil)
		if s.state.Swap(senderDone) == senderLingering {
			<-c.lingerSlots
		}
	}()
	cut := 0
	for {
		var answer *JSONRPCResponse
		ok := true
		select {
		case answer, ok = <-s.answers:
		case <-c.drained:
			select {
			case answer, ok = <-s.answers:
			default:
				ok = false
			}
		case <-s.ctx.Done():
		}
		if ok && s.ctx.Err() == nil {
			if !c.postReaderAnswer(s, answer, session) && s.ctx.Err() != nil {
				cut++
			}
			s.owed.Add(-1)
			continue
		}
		dropped := len(s.answers)
		if answer != nil {
			dropped++
		}
		if errors.Is(context.Cause(s.ctx), errTooManyLingering) {
			if dropped += cut; dropped > 0 {
				c.logger.Error("dropping the answers an ended stream still owes, unconfirmed: too many senders of ended streams",
					"dropped", dropped, "lingering", maxLingeringSenders)
			}
		} else if dropped > 0 {
			c.logger.Error("Close's wait has ended, dropping the answers still queued", "dropped", dropped)
		}
		return
	}
}

// endStream ends s, once. Its sender, with answers owed, lingers to post them
// in a slot of lingerSlots; with none free it drops them and cuts the one in
// flight, so a server that ends streams and takes no answer costs no more.
func (s *serverStream) endStream() {
	a := s.sender
	if s.ended || a == nil {
		s.ended = true
		return
	}
	s.ended = true
	if a.owed.Load() > 0 {
		select {
		case a.c.lingerSlots <- struct{}{}:
			if !a.state.CompareAndSwap(senderLive, senderLingering) {
				<-a.c.lingerSlots
			}
		default:
			a.cancel(errTooManyLingering)
		}
	}
	close(a.answers)
}

// postReaderAnswer posts a queued answer of s's, owed under session, on a
// context of its own that the end of s.ctx cuts (cutPost), for answerTimeout
// at most, and reports whether the server answered. A panic in the caller's
// code the POST runs is logged, and the sender goes on, as on each goroutine
// of the transport's that runs a callback registered on it (callContained);
// NewIO's streams and the stderr Writer are not.
func (c *StreamableHTTP) postReaderAnswer(s *answerSender, response *JSONRPCResponse, session string) (answered bool) {
	defer func() {
		if r := recover(); r != nil {
			c.logger.Error("panic posting an answer to the server", "panic", r)
		}
	}()
	p := &answerPost{returned: make(chan struct{})}
	ctx, cut := context.WithCancelCause(context.WithoutCancel(s.ctx))
	defer cut(nil)
	stop := context.AfterFunc(s.ctx, func() { c.cutPost(p, cut, context.Cause(s.ctx)) })
	defer func() {
		stop()
		if p.state.Swap(postDone) == postSpared {
			<-c.sparedSlots
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, c.answerTimeout)
	defer cancel()
	return c.postAnswer(ctx, cancel, response, session, p)
}

// answerPost is an answer POST's state, postSending to postDone: cutPost and
// the first byte traced with it (sendHTTP) move it, a later hop's leaves it.
type answerPost struct {
	state    atomic.Int32
	returned chan struct{} // closed as its round trip returns (sendHTTP)
}

func (p *answerPost) gotFirstResponseByte() {
	if !p.state.CompareAndSwap(postSending, postBegun) && p.state.Load() == postCut {
		holdCutReader(p.returned)
	}
}

const (
	postSending int32 = iota
	postBegun
	postCut
	postSpared
	postDone
)

// cutPost cuts p, an answer's POST, with cause, unless its response has
// begun (maxLingeringSenders): net/http reads the first response byte before
// it pools the connection, on one goroutine. Such a POST is spared in a slot
// of sparedSlots, to finish within its answerTimeout; with none free, cut too.
func (c *StreamableHTTP) cutPost(p *answerPost, cut context.CancelCauseFunc, cause error) {
	if p.state.CompareAndSwap(postSending, postCut) {
		cut(cause)
		return
	}
	select {
	case c.sparedSlots <- struct{}{}:
		if !p.state.CompareAndSwap(postBegun, postSpared) {
			<-c.sparedSlots
		}
	default:
		cut(cause)
	}
}

// holdCutReader holds net/http's reader of a POST cut before its response
// began until the round trip returns, which net/http's does once it has
// closed the connection, so it is not pooled; a tenth of closeAnswersTimeout
// at most, as a RoundTripper may trace on the round trip's goroutine or wait
// past the cut for its own request (sendHTTP): on HTTP/2 every call on that
// request's connection waits too, the MCP one's if it goes there on the
// client's transport. A wrapper returning before its round trip ends it early.
func holdCutReader(returned <-chan struct{}) {
	t := time.NewTimer(closeAnswersTimeout / 10)
	defer t.Stop()
	select {
	case <-returned:
	case <-t.C:
	}
}

// awaitReaderAnswers waits, once Close has drained the readers, while the
// senders post the answers queued before it, for closeAnswersTimeout at most
// (answerTimeout if shorter); the rest is dropped, no sender starts. Past the
// bound it waits a tenth as long again for the senders it cut, not until they
// end: Close may run on a sender, in the caller's code the POST runs. A POST
// the cut spared (cutPost) may go on after Close, for its answerTimeout.
func (c *StreamableHTTP) awaitReaderAnswers() {
	c.sendersMu.Lock()
	c.sendersClosed = true
	c.sendersMu.Unlock()
	done := make(chan struct{})
	go func() {
		c.senders.Wait()
		close(done)
	}()
	bound := min(closeAnswersTimeout, c.answerTimeout)
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		c.stopAnswering()
		timer.Reset(bound / 10)
		select {
		case <-done:
		case <-timer.C:
		}
	}
	c.stopAnswering()
}

// sendResponseToServer sends a response back to the server via HTTP POST,
// owed under the current session. Close cuts it short.
func (c *StreamableHTTP) sendResponseToServer(ctx context.Context, response *JSONRPCResponse) {
	session, _ := c.sessionID.Load().(string)
	c.sendAnswer(ctx, response, session)
}

// sendAnswer is sendResponseToServer for an answer owed under session.
func (c *StreamableHTTP) sendAnswer(ctx context.Context, response *JSONRPCResponse, session string) {
	ctx, cancel := c.contextAwareOfClientClose(ctx)
	c.postAnswer(ctx, cancel, response, session, nil)
}

// errSessionNotCurrent refuses an answer or a resume owed under another session.
var errSessionNotCurrent = errors.New("the session the message is owed under is no longer current")

// postAnswer posts response, owed under session, on ctx as post, if set
// (sendHTTP), then calls cancel, and reports whether the server answered the
// POST; once session is no longer current, it drops the answer, logged.
func (c *StreamableHTTP) postAnswer(ctx context.Context, cancel context.CancelFunc, response *JSONRPCResponse, session string, post *answerPost) bool {
	if response == nil {
		cancel()
		c.logger.Error("cannot send nil response to server")
		return false
	}

	responseBody, err := json.Marshal(response)
	if err != nil {
		cancel()
		c.logger.Error("failed to marshal response", "err", err)
		return false
	}

	resp, _, err := c.sendHTTP(ctx, http.MethodPost, bytes.NewReader(responseBody), "application/json, text/event-stream", nil, false, &session, post)
	if errors.Is(err, errSessionNotCurrent) {
		cancel()
		c.logger.Error("dropping an answer owed under a session that has ended", "id", response.ID.String())
		return false
	}
	if err != nil {
		releaseResponse(cancel, resp)
		c.logger.Error("failed to send response to server", "err", err)
		return false
	}
	defer releaseResponse(cancel, resp)

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		body, _ := readErrorBody(resp.Body)
		c.logger.Error("server rejected response", "status", resp.StatusCode, "body_len", len(body))
	}
	return true
}
