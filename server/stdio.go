package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/pbednarcik/flexmcp/internal/jsonrpc"
	"github.com/pbednarcik/flexmcp/mcp"
)

// StdioContextFunc is a function that takes an existing context and returns
// a potentially modified context.
// This can be used to inject context values from environment variables,
// for example.
type StdioContextFunc func(ctx context.Context) context.Context

// StdioServer wraps a MCPServer and handles stdio communication.
// It provides a simple way to create command-line MCP servers that
// communicate via standard input/output streams using JSON-RPC messages.
type StdioServer struct {
	server      *MCPServer
	errLogger   *log.Logger
	contextFunc StdioContextFunc

	// session is the one client's session: stdio serves a single client for
	// the life of the server, and each server has its own.
	session *stdioSession

	// Thread-safe tool call processing
	toolCallQueue  chan *toolCallWork
	workerWg       sync.WaitGroup
	requestWg      sync.WaitGroup // Tracks in-flight request handlers
	workerPoolSize int
	queueSize      int
	writeMu        sync.Mutex   // Protects concurrent writes
	encoder        encodeWriter // under writeMu

	// responses carries every response to the one goroutine that writes
	// stdout, which writes a response after the notifications queued
	// before it; writerDone closes when that goroutine has written its last.
	// listenDone is the caller's cancel of Listen: a response waiting to be
	// queued gives up on it, and the writer writes nothing more, ending once
	// a write it is in returns. A failed write ends Listen: the writer keeps
	// the error in writeErr, closes writeFailed, and stops the input through
	// stopInput; nothing more is written.
	responses   chan stdioResponse
	writerDone  chan struct{}
	listenDone  <-chan struct{}
	writeFailed chan struct{}
	writeErr    error
	stopInput   context.CancelFunc

	// cancelled remembers which in-flight requests the client cancelled by
	// notification, so that nothing more is sent for them.
	cancelled cancelledRequests

	// listening is set while a Listen runs: the state above serves one Listen
	// at a time, so a second one beside it is refused.
	listening atomic.Bool
}

// ErrStdioServerListening is returned when Listen is called while a previous
// Listen on the same StdioServer is still running.
var ErrStdioServerListening = errors.New("stdio server is already listening")

// cancelledRequests tracks the requests in flight on a stdio server and which
// of them the client cancelled with notifications/cancelled. After a cancel
// the server sends nothing more for that request, not even the error its
// handler returns on the cancelled context: the client has stopped waiting.
// Each request gets a token, which is what its state is kept under: a client
// may reuse an id once it has cancelled the request on it, and the cancelled
// request, its response perhaps still queued, must not be taken for the new
// one, nor the new one for it. The id, as requestIDValue decodes it (exact
// for an integer), names the request in flight on it, queued or running, the
// one a cancel means; a second request on that id is refused while it is
// (BaseProtocol.md row 4), and a cancel frees the id at once. A refusal gets
// a token of its own, never in latest, and is dropped when, at its write,
// the request it was refused for is no longer the one in flight on the id:
// cancelled, answered, or the id taken by a new request, on which the
// refusal would land. Writing it finishes its own token and nothing else.
type cancelledRequests struct {
	mu        sync.Mutex
	tokens    uint64
	latest    map[any]uint64    // id -> the token of the request in flight on it
	cancelled map[uint64]bool   // token -> whether the request was cancelled
	refusals  map[uint64]uint64 // an unwritten refusal's token -> the token of the request it was refused for
}

// comparableID reports whether id can key the map: a request id is a string or
// an integer, and anything else is refused before it gets here, but a map key
// that is not comparable would panic.
func comparableID(id any) bool {
	switch id.(type) {
	case int64, json.Number, string:
		return true
	}
	return false
}

// start records a request on id as in flight and returns its token. free is
// false when a request on id is in flight already, queued or running: that
// one is left as it is, and the token is the refusal's, which finish drops
// once that one is no longer in flight on id.
func (c *cancelledRequests) start(id any) (token uint64, free bool) {
	if !comparableID(id) {
		return 0, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.latest == nil {
		c.latest = make(map[any]uint64)
		c.cancelled = make(map[uint64]bool)
		c.refusals = make(map[uint64]uint64)
	}
	if inFlight, taken := c.latest[id]; taken {
		c.tokens++
		c.refusals[c.tokens] = inFlight
		return c.tokens, false
	}
	c.tokens++
	c.latest[id] = c.tokens
	c.cancelled[c.tokens] = false
	return c.tokens, true
}

// reset forgets every request: nothing is in flight when Listen starts.
func (c *cancelledRequests) reset() {
	c.mu.Lock()
	c.latest, c.cancelled, c.refusals = nil, nil, nil
	c.mu.Unlock()
}

// cancel marks the request in flight on id as cancelled and frees the id,
// which a new request may then take while the cancelled one finishes; an id
// with none is ignored, as an invalid cancellation should be.
func (c *cancelledRequests) cancel(id any) {
	if !comparableID(id) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if token, ok := c.latest[id]; ok {
		c.cancelled[token] = true
		delete(c.latest, id)
	}
}

// isCancelled reports whether the client cancelled the request token while
// it was in flight.
func (c *cancelledRequests) isCancelled(token uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cancelled[token]
}

// finish forgets the request token and reports whether it was cancelled
// while in flight. A later request on the same id is left as it is. For a
// refusal's token it reports whether the request the refusal was refused
// for is no longer in flight on id, cancelled or answered: the id is free
// then, and the refusal is dropped.
func (c *cancelledRequests) finish(id any, token uint64) bool {
	if token == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if refusedFor, refusal := c.refusals[token]; refusal {
		delete(c.refusals, token)
		return c.latest[id] != refusedFor
	}
	cancelled := c.cancelled[token]
	delete(c.cancelled, token)
	if c.latest[id] == token {
		delete(c.latest, id)
	}
	return cancelled
}

// toolCallWork represents a queued tool call request
type toolCallWork struct {
	ctx     context.Context
	id      any // JSON-RPC id, so a recovered panic stays correlatable
	token   uint64
	filed   *filedRequest // the call as the read loop filed it, released by whoever ends it; or nil
	message json.RawMessage
	read    *requestEnvelope // the message read for the core, or nil
}

// stdioResponse is a response queued for the writer, with the id and token
// of the request it answers: the writer drops it when the client cancelled
// the request meanwhile.
type stdioResponse struct {
	id      any
	token   uint64
	message mcp.JSONRPCMessage
}

// StdioOption defines a function type for configuring StdioServer
type StdioOption func(*StdioServer)

// WithErrorLogger sets the error logger for the server
func WithErrorLogger(logger *log.Logger) StdioOption {
	return func(s *StdioServer) {
		s.errLogger = logger
	}
}

// WithStdioContextFunc sets a function that will be called to customise the context
// to the server. Note that the stdio server uses the same context for all requests,
// so this function will only be called once per server instance.
func WithStdioContextFunc(fn StdioContextFunc) StdioOption {
	return func(s *StdioServer) {
		s.contextFunc = fn
	}
}

// WithWorkerPoolSize sets the number of workers for processing tool calls
func WithWorkerPoolSize(size int) StdioOption {
	return func(s *StdioServer) {
		const maxWorkerPoolSize = 100
		if size > 0 && size <= maxWorkerPoolSize {
			s.workerPoolSize = size
		} else if size > maxWorkerPoolSize {
			s.errLogger.Printf("Worker pool size %d exceeds maximum (%d), using maximum", size, maxWorkerPoolSize)
			s.workerPoolSize = maxWorkerPoolSize
		}
	}
}

// WithQueueSize sets the size of the tool call queue
func WithQueueSize(size int) StdioOption {
	return func(s *StdioServer) {
		const maxQueueSize = 10000
		if size > 0 && size <= maxQueueSize {
			s.queueSize = size
		} else if size > maxQueueSize {
			s.errLogger.Printf("Queue size %d exceeds maximum (%d), using maximum", size, maxQueueSize)
			s.queueSize = maxQueueSize
		}
	}
}

// stdioSession is the session of a stdio server's one client. Every request
// and every subscriptions/listen stream of that client shares it, so it
// holds the client's streams and tags what it delivers on them.
type stdioSession struct {
	clientInfoStore     // provides Get/SetClientInfo and Get/SetClientCapabilities via method promotion
	subscriptionStreams // the client's subscriptions/listen streams
	logLevelStore       // the level a handshake-era client set with logging/setLevel

	notifications chan mcp.JSONRPCNotification
	initialized   atomic.Bool
}

var _ SessionWithLogging = (*stdioSession)(nil)

// A stdio session holds its client's streams for the client's life, so it
// takes the stream path, not SessionWithSubscriptionFilter's.
var _ SessionWithSubscriptionStreams = (*stdioSession)(nil)

func (s *stdioSession) SessionID() string {
	return "stdio"
}

func (s *stdioSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return s.notifications
}

func (s *stdioSession) Initialize() {
	s.initialized.Store(true)
}

func (s *stdioSession) Initialized() bool {
	return s.initialized.Load()
}

var (
	_ ClientSession                  = (*stdioSession)(nil)
	_ SessionWithClientInfo          = (*stdioSession)(nil)
	_ SessionWithSubscriptionStreams = (*stdioSession)(nil)
)

// NewStdioServer creates a new stdio server wrapper around an MCPServer.
// Errors are logged to stderr until SetErrorLogger or WithErrorLogger says
// otherwise; stdout carries nothing but protocol messages.
func NewStdioServer(server *MCPServer) *StdioServer {
	return &StdioServer{
		server:         server,
		errLogger:      log.New(os.Stderr, "", log.LstdFlags),
		session:        &stdioSession{notifications: make(chan mcp.JSONRPCNotification, 100)},
		workerPoolSize: 5,
		queueSize:      100,
	}
}

// SetErrorLogger configures where error messages from the StdioServer are logged.
// The provided logger will receive all error messages generated during server operation.
func (s *StdioServer) SetErrorLogger(logger *log.Logger) {
	s.errLogger = logger
}

// SetContextFunc sets a function that will be called to customise the context
// to the server. Note that the stdio server uses the same context for all requests,
// so this function will only be called once per server instance.
func (s *StdioServer) SetContextFunc(fn StdioContextFunc) {
	s.contextFunc = fn
}

// writeLoop is the one writer of stdout. It writes the session's
// notifications as they come, and each response once every notification
// queued before it is out: a handler's notifications are queued before it
// returns, so a request's own precede its response, and progress stops
// with the request that reported it (Patterns.md row 34). It runs until
// responses is closed, which Listen does once every request is answered,
// and writes the notifications still queued before it returns.
func (s *StdioServer) writeLoop(stdout io.Writer) {
	defer close(s.writerDone)
	for {
		select {
		case notification := <-s.session.notifications:
			s.write(notification, stdout)
		case response, ok := <-s.responses:
			s.drainNotifications(stdout)
			if !ok {
				return
			}
			// A request cancelled while its response waited here is not
			// answered either (Transports.md row 6): the decision is made at
			// the write, the last moment it can be.
			if s.cancelled.finish(response.id, response.token) {
				continue
			}
			s.write(response.message, stdout)
		}
	}
}

// drainNotifications writes the notifications queued so far: those, and
// not every one that keeps coming while they are written, precede the
// response that follows. This goroutine is the channel's one receiver, so
// what was counted is there to take.
func (s *StdioServer) drainNotifications(stdout io.Writer) {
	for range len(s.session.notifications) {
		s.write(<-s.session.notifications, stdout)
	}
}

// listenCancelled reports whether the caller cancelled Listen.
func (s *StdioServer) listenCancelled() bool {
	return isClosed(s.listenDone)
}

// isClosed reports whether c is closed; a nil c never is.
func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// write writes one message to stdout. The first failure ends Listen, which
// returns the error: the client is gone, and nothing more could reach it;
// what is still queued is dropped. So is everything after the caller's
// cancel of Listen, which asks for the end: a writer the cancel left in a
// write drops the rest of its queue once that write returns, and ends
// before the next Listen starts.
//
// A message that cannot be encoded, such as a tool result holding NaN, is no
// failure of stdout: nothing of it was written. A response is answered with
// an internal error in its place, anything else is dropped, and the cause is
// logged.
func (s *StdioServer) write(message mcp.JSONRPCMessage, stdout io.Writer) {
	if s.writeErr != nil || s.listenCancelled() {
		return
	}
	err := s.writeResponse(message, stdout)
	if errors.Is(err, errNotEncoded) {
		s.errLogger.Printf("A message that cannot be encoded was not sent: %v", err)
		standIn, ok := answerInPlaceOf(message)
		if !ok {
			return
		}
		err = s.writeResponse(standIn, stdout)
	}
	if err == nil {
		return
	}
	s.errLogger.Printf("Error writing to stdout, ending Listen: %v", err)
	s.writeErr = err
	close(s.writeFailed)
	s.stopInput()
}

// queue hands a response to the writer, with the id and token of the
// request it answers, nil for none. It gives up when the caller cancelled
// Listen, which does not wait on a client that stopped reading.
func (s *StdioServer) queue(id any, token uint64, response mcp.JSONRPCMessage) {
	select {
	case s.responses <- stdioResponse{id: id, token: token, message: response}:
	case <-s.listenDone:
	}
}

// inputLine is one line of stdin, or the error that ended the reading.
type inputLine struct {
	text []byte
	err  error
}

// maxRetainedInputLine is the longest line whose buffer the read loop keeps
// for the next line; a longer one's is let go, so that one large message does
// not hold its size for the life of the server.
const maxRetainedInputLine = 1 << 20

// readInputLine reads the next line of r, newline included, and returns it in
// bytes of its own, with the buffer to read the next line into. A last line
// without a newline comes with io.EOF. A line that fits in r's buffer is
// copied straight out of it; a longer one is gathered in buf first.
func readInputLine(r *bufio.Reader, buf []byte) (line, next []byte, err error) {
	chunk, err := r.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		if len(chunk) > 0 {
			line = bytes.Clone(chunk)
		}
		return line, buf, err
	}
	buf = append(buf[:0], chunk...)
	for errors.Is(err, bufio.ErrBufferFull) {
		chunk, err = r.ReadSlice('\n')
		buf = append(buf, chunk...)
	}
	line = bytes.Clone(buf)
	if cap(buf) > maxRetainedInputLine {
		buf = nil
	}
	return line, buf, err
}

// processInputStream reads stdin line by line and processes each message.
// It returns nil at EOF, the normal end of a stdio server (the client closes
// stdin to shut it down), the context's error when the context ends first,
// or the error that reading or processing hit.
//
// One goroutine reads for the life of the loop, a bounded number of lines
// ahead of processing. A blocking read cannot be interrupted, so when the
// context ends first that goroutine stays in its read until stdin closes;
// the loop itself returns at once.
func (s *StdioServer) processInputStream(ctx context.Context, reader *bufio.Reader) error {
	lines := make(chan inputLine, 64)
	go func() {
		var buf []byte
		for {
			var text []byte
			var err error
			text, buf, err = readInputLine(reader, buf)
			select {
			case lines <- inputLine{text: text, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line := <-lines:
			if line.err != nil {
				if errors.Is(line.err, io.EOF) {
					// A last line without a newline is served before the
					// end of input ends the loop.
					if len(line.text) > 0 {
						if err := s.processMessage(ctx, line.text); err != nil {
							return err
						}
					}
					return nil
				}
				s.errLogger.Printf("Error reading input: %v", line.err)
				return line.err
			}
			if err := s.processMessage(ctx, line.text); err != nil {
				s.errLogger.Printf("Error handling message: %v", err)
				return err
			}
		}
	}
}

// toolCallWorker processes tool calls from the queue
func (s *StdioServer) toolCallWorker(ctx context.Context) {
	defer s.workerWg.Done()

	for {
		select {
		case work, ok := <-s.toolCallQueue:
			if !ok {
				// Channel closed, exit worker
				return
			}
			// The end of input is the shutdown: a call still queued then is
			// dropped, not started, and so is one the client cancelled while
			// it waited, which no handler is there yet to stop. Passing this
			// check admits the call to running work, which the shutdown and a
			// cancellation stop through its context like any other; it does
			// not make the handler's entry atomic with either.
			if ctx.Err() != nil || s.cancelled.isCancelled(work.token) {
				s.server.releaseRequest(work.filed)
				s.cancelled.finish(work.id, work.token)
				continue
			}
			// Process the tool call with panic recovery so a single
			// panicking handler does not kill the worker permanently.
			response := func() (resp mcp.JSONRPCMessage) {
				// Deferred, so that a handler which ends its goroutine releases
				// the call too; and before the answer, by which the id is free.
				defer s.server.releaseRequest(work.filed)
				defer func() {
					if r := recover(); r != nil {
						s.errLogger.Printf("panic recovered in stdio tool call worker: %v", r)
						resp = createErrorResponse(work.id, mcp.INTERNAL_ERROR, internalErrorMessage)
					}
				}()
				return s.server.handleMessageRead(work.ctx, work.message, work.read)
			}()
			s.answer(work.id, work.token, response)
		case <-ctx.Done():
			return
		}
	}
}

// answer queues a request's response for the writer, which drops it if the
// client cancels the request before it is written.
func (s *StdioServer) answer(id any, token uint64, response mcp.JSONRPCMessage) {
	if response == nil {
		s.cancelled.finish(id, token)
		return
	}
	s.queue(id, token, response)
}

// Listen starts listening for JSON-RPC messages on the provided input and
// writes responses to the provided output. It runs until the input ends,
// the context is cancelled, or reading the input or writing the output
// fails, and returns that error: a failed write ends it, since the client
// is gone.
//
// A cancelled Listen returns without waiting for a write to an output
// nobody reads; nothing more is written after that write returns. A later
// Listen on the same server starts once that write has returned, or
// returns the context's error if its own context ends first. A Listen made
// while another runs on the same server returns [ErrStdioServerListening] at
// once, reading and writing nothing.
func (s *StdioServer) Listen(
	ctx context.Context,
	stdin io.Reader,
	stdout io.Writer,
) error {
	if !s.listening.CompareAndSwap(false, true) {
		return ErrStdioServerListening
	}
	defer s.listening.Store(false)

	// The last Listen's writer, when that Listen's cancel left it in a
	// write, ends once the write returns: this Listen starts after it, so
	// that the two never share the server's state, or wait for its own
	// cancel.
	if s.writerDone != nil && !isClosed(s.writerDone) {
		select {
		case <-s.writerDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Initialize the tool call queue
	s.toolCallQueue = make(chan *toolCallWork, s.queueSize)
	s.responses = make(chan stdioResponse, 16)
	s.writerDone = make(chan struct{})
	s.writeFailed = make(chan struct{})
	s.writeErr = nil
	// A response the last Listen's cancel left queued never finished its
	// request; nothing is in flight now.
	s.cancelled.reset()

	// The one client's session, for the life of this Listen.
	if err := s.server.RegisterSession(ctx, s.session); err != nil {
		return fmt.Errorf("register session: %w", err)
	}
	defer s.server.UnregisterSession(ctx, s.session.SessionID())
	ctx = s.server.WithContext(ctx, s.session)

	// Add in any custom context.
	if s.contextFunc != nil {
		ctx = s.contextFunc(ctx)
	}

	// Requests are served on their own goroutines. Cancelling this context when
	// input processing ends releases any handler still blocked on it, so none
	// outlives the session it was registered against. The caller's own cancel
	// is kept apart: it ends the wait for the writer below.
	callerDone := ctx.Done()
	ctx, cancelRequests := context.WithCancel(ctx)
	defer cancelRequests()
	s.listenDone, s.stopInput = callerDone, cancelRequests

	reader := bufio.NewReader(stdin)

	// Start worker pool for tool calls
	for i := 0; i < s.workerPoolSize; i++ {
		s.workerWg.Add(1)
		go s.toolCallWorker(ctx)
	}

	// Start the one writer of stdout
	go s.writeLoop(stdout)

	// Process input stream
	err := s.processInputStream(ctx, reader)

	// Shutdown workers gracefully, then the writer, once nothing more can
	// be queued: what was queued is still written, unless the caller
	// cancelled Listen, which asks for the end: a writer stuck on a client
	// that stopped reading would hold it for good.
	cancelRequests()
	close(s.toolCallQueue)
	s.workerWg.Wait()
	// A worker that saw the shutdown first left its queue as it was: the
	// calls still in it are started by nobody.
	for work := range s.toolCallQueue {
		s.server.releaseRequest(work.filed)
	}
	s.requestWg.Wait()
	close(s.responses)
	select {
	case <-s.writerDone:
	case <-callerDone:
	}

	// A failed write ended the input; its error is the one to report.
	select {
	case <-s.writeFailed:
		err = s.writeErr
	default:
	}
	return err
}

// processMessage handles a single JSON-RPC message: it parses the message,
// has the wrapped MCPServer process it, and queues any response for the
// writer. Returns an error when the message cannot be taken up.
func (s *StdioServer) processMessage(ctx context.Context, line []byte) error {
	// If line is empty, likely due to ctx cancellation
	if len(line) == 0 {
		return nil
	}

	rawMessage, baseMessage, read, parsed, ok := stdioMessage(line)
	if !ok {
		s.queue(nil, 0, createErrorResponse(nil, mcp.PARSE_ERROR, "Parse error"))
		return nil
	}

	// Tool calls go to the worker pool, so a slow one never blocks the read loop.
	// A response is never answered, whatever its id, and the stdio server sends
	// no request for one to answer: it is dropped before any id bookkeeping. A
	// message with a method member is a request, whatever it carries besides.
	if parsed && !jsonrpc.MethodOf(baseMessage.Method, rawMessage).Present && len(baseMessage.RawID) > 0 && (len(baseMessage.Result) > 0 || len(baseMessage.Error) > 0) {
		return nil
	}
	id, validID := requestIDValue(baseMessage.RawID)
	if parsed && !validID {
		s.queue(nil, 0, createErrorResponse(nil, mcp.INVALID_REQUEST, "Invalid request id"))
		return nil
	}
	var token uint64
	if parsed && id != nil {
		// The id is taken here, on the read loop, before the request is
		// queued or handed to a goroutine: a duplicate of one waiting in the
		// queue is refused as one already running is, and leaves the
		// request in flight on the id, and a cancel naming it, alone.
		var free bool
		if token, free = s.cancelled.start(id); !free {
			s.refuseInFlight(ctx, id, token, baseMessage.Method, rawMessage)
			return nil
		}
	}
	// The request is filed for cancellation here too, before the next line
	// is read, and served in the context it was filed with: a cancel that
	// follows it at once finds it, queued or not yet started, and a request
	// that reuses the id after the cancel finds the id free. Whoever ends
	// the request releases it. An id that is free here and taken in the
	// core is held by a request filed beside this loop, one a handler made
	// of the core on that id from inside its own or one of another user of
	// the session's id: it is left to the core, which refuses the request
	// as in flight, or files it if the id is free by then.
	requestCtx := ctx
	var filed *filedRequest
	if parsed && id != nil {
		if filed = s.server.fileRequest(ctx, id); filed != nil {
			requestCtx = filed
		}
	}
	if parsed && baseMessage.Method == string(mcp.MethodToolsCall) {
		// Queue tool calls for processing by workers
		select {
		case s.toolCallQueue <- &toolCallWork{
			ctx:     requestCtx,
			id:      id,
			token:   token,
			filed:   filed,
			message: rawMessage,
			read:    read,
		}:
			return nil
		case <-ctx.Done():
			s.server.releaseRequest(filed)
			return ctx.Err()
		default:
			// The queue is full: the call is refused at once rather than run
			// on the read loop, which must keep reading so that the end of
			// input, the shutdown, is seen however many lines wait behind it.
			// The pool and the queue bound the tool calls in flight. A call
			// without an id is a notification, dropped without a reply.
			s.errLogger.Printf("Tool call queue full, refusing the call")
			s.server.releaseRequest(filed)
			if id != nil {
				s.answer(id, token, createErrorResponse(id, mcp.INTERNAL_ERROR,
					"server busy: the tool call queue is full, retry later"))
			}
			return nil
		}
	}

	// Serve requests off the read loop: a handler that blocks, such as
	// subscriptions/listen, must not stall it; the writer serialises the
	// responses.
	if parsed && id != nil {
		s.requestWg.Go(func() {
			s.handleRequest(requestCtx, filed, id, token, rawMessage, read)
		})
		return nil
	}

	// A cancellation is noted before the core acts on it, so the cancelled
	// request's response is dropped whenever its handler returns. One the
	// core refuses is not, whether for member names that only fold onto the
	// defined ones or for its JSON-RPC version: the request goes on, and is
	// answered.
	if parsed {
		if cancelled, noted := stdioCancelNoted(rawMessage, baseMessage, read); noted {
			s.cancelled.cancel(cancelled)
		}
	}

	// Notifications carry no response and must not queue behind a request.
	response := s.handleMessage(ctx, id, rawMessage, read)

	// Only write response if there is one (not for notifications)
	if response != nil {
		s.queue(nil, 0, response)
	}

	return nil
}

// stdioMembers is what the read loop needs of a message before it hands it
// over.
type stdioMembers struct {
	Method string          `json:"method"`
	RawID  json.RawMessage `json:"id,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
	Params struct {
		RequestID json.RawMessage `json:"requestId"`
	} `json:"params"`
}

// stdioCancelNoted reports whether message, a notification the read loop
// could read, is a cancellation the core acts on, and the id of the request
// it names: the read loop notes that one, and no other.
func stdioCancelNoted(message json.RawMessage, members stdioMembers, read *requestEnvelope) (id any, noted bool) {
	if members.Method != string(mcp.MethodNotificationCancelled) ||
		!isJSONRPCVersion(stdioVersion(message, read)) ||
		checkMemberNames(message, mcp.MethodNotificationCancelled).err() != nil {
		return nil, false
	}
	id, _ = requestIDValue(members.Params.RequestID)
	return id, true
}

// stdioVersion is the jsonrpc member of a message as the core will read it:
// from the read it takes over, or, for a message that does not read whole,
// decoded on its own as the core decodes it then. One that is no string is
// no version: the core refuses the message.
func stdioVersion(message json.RawMessage, read *requestEnvelope) string {
	if read != nil {
		return read.JSONRPC
	}
	var member struct {
		JSONRPC string `json:"jsonrpc"`
	}
	if json.Unmarshal(message, &member) != nil {
		return ""
	}
	return member.JSONRPC
}

// readStdioMessage reads a message once, for the read loop and the core; ok
// is false when not even the members the loop needs can be read. read is the
// read the core takes over; when the message does not read whole (params or
// _meta not an object, a member named twice), it is nil, and the members are
// decoded on their own, as they always were.
func readStdioMessage(message json.RawMessage) (members stdioMembers, read *requestEnvelope, ok bool) {
	read = new(requestEnvelope)
	if readEnvelope(message, read) != nil {
		return readStdioMembers(message)
	}
	members.Method = string(read.Method)
	members.RawID, members.Result, members.Error = read.RawID, read.Result, read.Error
	members.Params.RequestID = read.Params.RequestID
	return members, read, true
}

// readStdioMembers decodes the members on their own.
func readStdioMembers(message json.RawMessage) (stdioMembers, *requestEnvelope, bool) {
	var members stdioMembers
	ok := json.Unmarshal(message, &members) == nil
	return members, nil, ok
}

// stdioMessage reads the JSON-RPC message line holds, its members as
// readStdioMessage reads them; ok is false when the line is not JSON. The
// message is the line without the JSON whitespace around it, as a
// json.RawMessage decoded from it was. Only a message the envelope does not
// read is checked: one it reads is JSON.
func stdioMessage(line []byte) (message json.RawMessage, members stdioMembers, read *requestEnvelope, parsed, ok bool) {
	message = bytes.Trim(line, " \t\r\n")
	members, read, parsed = readStdioMessage(message)
	if read == nil && !json.Valid(message) {
		return nil, stdioMembers{}, nil, false, false
	}
	return message, members, read, parsed, true
}

// refuseInFlight answers a request whose id is in flight already, off the
// read loop, which must not wait on a client that stopped reading: the error
// hooks see ErrRequestIDInFlight, as for the core's refusal, and the error
// repeats the id (BaseProtocol.md row 10). Nothing else runs for it. token is
// the refusal's own: the writer drops the refusal when the request in flight
// on the id is cancelled or answered before it is written. A panicking hook
// is recovered, as in handleMessage, and the duplicate gets an internal
// error.
func (s *StdioServer) refuseInFlight(ctx context.Context, id any, token uint64, method string, message json.RawMessage) {
	s.requestWg.Go(func() {
		response := func() (response mcp.JSONRPCMessage) {
			defer func() {
				if r := recover(); r != nil {
					s.errLogger.Printf("panic recovered in stdio message handler: %v", r)
					response = createErrorResponse(id, mcp.INTERNAL_ERROR, internalErrorMessage)
				}
			}()
			s.server.hooks.onError(ctx, id, mcp.MCPMethod(method), message, ErrRequestIDInFlight)
			return createErrorResponse(id, mcp.INVALID_REQUEST, ErrRequestIDInFlight.Error())
		}()
		s.queue(id, token, response)
	})
}

// handleMessage runs HandleMessage, recovering a panicking handler so that
// it can't end the process. A request gets an INTERNAL_ERROR response
// carrying its id; a notification (nil id) gets no response at all.
func (s *StdioServer) handleMessage(ctx context.Context, id any, rawMessage json.RawMessage, read *requestEnvelope) (response mcp.JSONRPCMessage) {
	defer func() {
		if r := recover(); r != nil {
			s.errLogger.Printf("panic recovered in stdio message handler: %v", r)
			if id != nil {
				response = createErrorResponse(id, mcp.INTERNAL_ERROR, internalErrorMessage)
			}
		}
	}()
	return s.server.handleMessageRead(ctx, rawMessage, read)
}

// handleRequest serves one JSON-RPC request, releases it as the read loop
// filed it, and queues its response. id is the request's JSON-RPC id, so a
// recovered panic stays correlatable by the client. The release is deferred,
// so that a handler which ends its goroutine releases the request too, and
// comes before the answer, by which the id is free.
func (s *StdioServer) handleRequest(ctx context.Context, filed *filedRequest, id any, token uint64, rawMessage json.RawMessage, read *requestEnvelope) {
	response := func() mcp.JSONRPCMessage {
		defer s.server.releaseRequest(filed)
		return s.handleMessage(ctx, id, rawMessage, read)
	}()
	s.answer(id, token, response)
}

// writeResponse marshals and writes a JSON-RPC response message followed by a newline.
// Returns an error if marshaling or writing fails; one wrapping errNotEncoded
// when the message could not be encoded, and nothing was written.
func (s *StdioServer) writeResponse(
	response mcp.JSONRPCMessage,
	writer io.Writer,
) error {
	// Protect concurrent writes
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	// One write: lines from concurrent requests must not interleave. Encode
	// marshals the whole message, newline included, into a pooled buffer
	// before it writes, so nothing is written for a message that cannot be
	// encoded, and a large result is not copied into a buffer of its own.
	return s.encoder.encode(writer, nil, 0, response)
}

// ServeStdio is a convenience function that creates and starts a StdioServer with os.Stdin and os.Stdout.
// It sets up signal handling for graceful shutdown on SIGTERM and SIGINT.
// Returns an error if the server encounters any issues during operation.
func ServeStdio(server *MCPServer, opts ...StdioOption) error {
	s := NewStdioServer(server)

	for _, opt := range opts {
		opt(s)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Set up signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		<-sigChan
		cancel()
	}()

	return s.Listen(ctx, os.Stdin, os.Stdout)
}
