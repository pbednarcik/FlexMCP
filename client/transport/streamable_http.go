package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pbednarcik/flexmcp/internal/jsonrpc"
	"github.com/pbednarcik/flexmcp/mcp"
)

// StreamableHTTPCOption configures a StreamableHTTP transport client.
type StreamableHTTPCOption func(*StreamableHTTP)

// WithContinuousListening enables receiving server-to-client notifications when no request is in flight.
// In particular, if you want to receive global notifications from the server (like ToolListChangedNotification),
// you should enable this option.
//
// It will establish a standalone long-live GET HTTP connection to the server.
// https://modelcontextprotocol.io/specification/2025-03-26/basic/transports#listening-for-messages-from-the-server
// NOTICE: Even enabled, the server may not support this feature.
//
// Deprecated: protocol version 2026-07-28 removed the standalone GET stream
// (SEP-2575). A transport with this option enabled keeps the connection on a
// legacy protocol version; use Client.Listen to open a subscriptions/listen
// stream instead.
func WithContinuousListening() StreamableHTTPCOption {
	return func(sc *StreamableHTTP) {
		sc.getListeningEnabled = true
	}
}

// WithHTTPBasicClient sets a custom HTTP client on the StreamableHTTP transport.
//
// The default client follows a redirect only while the request's scheme, host
// and port stay the same, so the transport's headers go only to the server
// they were meant for. A client given here keeps its own redirect policy,
// unless OAuth is configured (WithHTTPOAuth).
func WithHTTPBasicClient(client *http.Client) StreamableHTTPCOption {
	return func(sc *StreamableHTTP) {
		sc.httpClient = client
		sc.callerClient = true
	}
}

// WithHTTPHeaders sets static headers for StreamableHTTP requests.
func WithHTTPHeaders(headers map[string]string) StreamableHTTPCOption {
	return func(sc *StreamableHTTP) {
		sc.headers = headers
	}
}

// WithHTTPHeaderFunc sets a function that returns headers for StreamableHTTP requests.
// It also runs inside Close, for the session DELETE, with a context that
// DELETE bounds; it must not wait on a lock held while Close is called.
func WithHTTPHeaderFunc(headerFunc HTTPHeaderFunc) StreamableHTTPCOption {
	return func(sc *StreamableHTTP) {
		sc.headerFunc = headerFunc
	}
}

// WithHTTPTimeout sets the timeout of the transport's HTTP client for a
// request and its stream. With WithHTTPBasicClient it goes on the
// transport's copy of that client, which is left as it is, whichever option
// comes first. Zero is no timeout.
func WithHTTPTimeout(timeout time.Duration) StreamableHTTPCOption {
	return func(sc *StreamableHTTP) {
		sc.timeout, sc.timeoutSet = timeout, true
	}
}

// WithHTTPOAuth enables OAuth authentication for the client.
func WithHTTPOAuth(config OAuthConfig) StreamableHTTPCOption {
	return func(sc *StreamableHTTP) {
		sc.oauthHandler = NewOAuthHandler(config)
	}
}

// WithHTTPLogger sets a custom structured logger for the StreamableHTTP
// transport. A nil logger falls back to slog.Default().
func WithHTTPLogger(logger *slog.Logger) StreamableHTTPCOption {
	return func(sc *StreamableHTTP) {
		if logger == nil {
			sc.logger = slog.Default()
			return
		}
		sc.logger = logger
	}
}

// WithLogger sets a custom structured logger for the StreamableHTTP transport.
//
// Deprecated: Use [WithHTTPLogger] instead.
func WithLogger(logger *slog.Logger) StreamableHTTPCOption {
	return WithHTTPLogger(logger)
}

// WithSession creates a client with a pre-configured session
func WithSession(sessionID string) StreamableHTTPCOption {
	return func(sc *StreamableHTTP) {
		sc.sessionID.Store(sessionID)
	}
}

// WithStreamableHTTPHost sets a custom Host header for the StreamableHTTP client, enabling manual DNS resolution.
// This allows connecting to an IP address while sending a specific Host header to the server.
// For example, connecting to "http://192.168.1.100:8080/mcp" but sending Host: "api.example.com"
func WithStreamableHTTPHost(host string) StreamableHTTPCOption {
	return func(sc *StreamableHTTP) {
		sc.host = host
	}
}

// WithHTTPMaxMessageBytes bounds the size of a message the client reads from
// the server: a JSON response body, or the data of one SSE event. Every line
// of an SSE stream, a comment's too, is bounded as well, with a few bytes more
// for the field's name and line end. A request whose response, or an event or
// line on its stream, is larger fails with ErrMessageTooLarge, and its stream
// is not resumed. A larger event or line on the GET stream ends that stream,
// which the client then opens again. The default is DefaultMaxMessageBytes;
// zero or less removes the bound.
func WithHTTPMaxMessageBytes(n int64) StreamableHTTPCOption {
	return func(sc *StreamableHTTP) {
		sc.maxMessageBytes = n
	}
}

// StreamableHTTP implements Streamable HTTP transport.
//
// It transmits JSON-RPC messages over individual HTTP requests. One message per request.
// The HTTP response body can either be a single JSON-RPC response,
// or an upgraded SSE stream that concludes with a JSON-RPC response for the same request.
//
// https://modelcontextprotocol.io/specification/2025-03-26/basic/transports
//
// Before protocol version 2026-07-28, a response stream the server ends
// before the response, once it has sent an event ID, is resumed with a GET
// carrying Last-Event-ID (SEP-1699). Streams that break off are not resumed
// (https://modelcontextprotocol.io/specification/2025-11-25/basic/transports#resumability-and-redelivery).
// A server may keep a resumed request open indefinitely, so callers should
// give requests a deadline.
type StreamableHTTP struct {
	serverURL  *url.URL
	target     string // serverURL as a string, the URL every request goes to
	httpClient *http.Client
	// callerClient is set when httpClient came from WithHTTPBasicClient: its
	// own redirect policy is kept unless OAuth is configured.
	callerClient bool
	// timeout is WithHTTPTimeout's, set when timeoutSet on the transport's
	// own client after the options, whichever option came first.
	timeout             time.Duration
	timeoutSet          bool
	headers             map[string]string
	headerFunc          HTTPHeaderFunc
	host                string
	logger              *slog.Logger
	getListeningEnabled bool
	// maxMessageBytes bounds a JSON answer and the data of one SSE event;
	// zero or less is no bound.
	maxMessageBytes int64
	// retryInterval is how long the GET listener waits before it connects
	// again, taken from the package variable when the transport is made: the
	// listener outlives Close, and must not read a variable tests set.
	retryInterval time.Duration

	sessionID       atomic.Value // string
	protocolVersion atomic.Value // string

	// sessionMu guards sessionEnded and the GET stream's connection, and
	// makes reading the session ID for a request and ending the session
	// exclusive.
	sessionMu sync.Mutex
	// sessionEnded is set when the server answers 404 for the session, and
	// closed and cleared when a new connection starts. Meanwhile requests fail
	// with ErrSessionTerminated rather than go out without a session ID, which
	// the server would reject or take as the start of another session.
	sessionEnded chan struct{}
	// listenSession is the session the GET stream is connected on, and
	// listenCancel ends that connection.
	listenSession string
	listenCancel  context.CancelFunc

	initialized     chan struct{}
	initializedOnce sync.Once

	notificationHandler func(mcp.JSONRPCNotification)
	notifyMu            sync.RWMutex

	// Request handler for incoming server-to-client requests (like sampling)
	requestHandler RequestHandler
	requestMu      sync.RWMutex
	// serverRequests counts the server requests being served, up to
	// maxServerRequestsInFlight.
	serverRequests atomic.Int32
	// senders counts the answer senders, for Close to wait for; once it
	// waits, sendersClosed is set under sendersMu, and none starts.
	senders       sync.WaitGroup
	sendersMu     sync.Mutex
	sendersClosed bool
	// lingerSlots holds a slot per sender that outlives its stream, up to
	// maxLingeringSenders (endStream), and sparedSlots as many for the POSTs
	// a cut let finish as their responses had begun (cutPost).
	lingerSlots chan struct{}
	sparedSlots chan struct{}
	// queueMu is held for reading by a reader from its check of closed to its
	// send (answerBesideReader). Close takes it once closed is, and closes
	// drained: from then on a sender posts what is queued and ends.
	queueMu sync.RWMutex
	drained chan struct{}
	// answering is the context queued answers are posted on; Close ends it.
	answering     context.Context
	stopAnswering context.CancelFunc
	// answerTimeout bounds the POST of an answer to a server message:
	// serverAnswerTimeout, shorter in tests.
	answerTimeout time.Duration
	// testHookSessionStarted, nil outside tests, runs when a new session
	// has been published and before a GET stream on another is cancelled.
	testHookSessionStarted func()

	// closing ends when Close runs, and closed is its Done channel; a
	// request's context watches closing through context.AfterFunc.
	closing        context.Context
	closeTransport context.CancelFunc
	closed         <-chan struct{}
	closeOnce      sync.Once

	// OAuth support
	oauthHandler *OAuthHandler
	// oauthRecipient is the base URL the transport set on oauthHandler: a
	// request carries a token only while the handler still targets it.
	oauthRecipient string
}

// NewStreamableHTTP creates a new Streamable HTTP transport with the given server URL.
// Returns an error if the URL is invalid.
func NewStreamableHTTP(serverURL string, options ...StreamableHTTPCOption) (*StreamableHTTP, error) {
	parsedURL, err := url.Parse(serverURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}

	smc := &StreamableHTTP{
		serverURL:   parsedURL,
		target:      parsedURL.String(),
		httpClient:  &http.Client{},
		headers:     make(map[string]string),
		logger:      slog.Default(),
		initialized: make(chan struct{}),

		retryInterval:   retryInterval,
		answerTimeout:   serverAnswerTimeout,
		lingerSlots:     make(chan struct{}, maxLingeringSenders),
		sparedSlots:     make(chan struct{}, maxLingeringSenders),
		drained:         make(chan struct{}),
		maxMessageBytes: DefaultMaxMessageBytes,
	}
	smc.closing, smc.closeTransport = context.WithCancel(context.Background())
	smc.closed = smc.closing.Done()
	smc.answering, smc.stopAnswering = context.WithCancel(context.Background())
	smc.sessionID.Store("") // set initial value to simplify later usage

	for _, opt := range options {
		if opt != nil {
			opt(smc)
		}
	}

	// If OAuth is configured, set the base URL for metadata discovery
	if smc.oauthHandler != nil {
		discoveryURL := *parsedURL
		discoveryURL.RawQuery = ""
		discoveryURL.Fragment = ""
		smc.oauthRecipient = discoveryURL.String()
		smc.oauthHandler.SetBaseURL(smc.oauthRecipient)
	}
	// The one binding site, after the options: a request's headers, and with
	// OAuth its token, stay on its origin.
	bound := smc.oauthHandler != nil || !smc.callerClient
	if bound {
		smc.httpClient = originBoundClient(smc.httpClient, smc.oauthHandler != nil && smc.oauthHandler.config.AllowPlainHTTP)
	}
	// The timeout goes on the transport's own client: the bound copy, or else
	// a copy of the caller's, which may be shared and is not written into.
	// The copy shares the caller's transport, jar and redirect policy.
	if smc.timeoutSet {
		if !bound {
			callers := *smc.httpClient
			smc.httpClient = &callers
		}
		smc.httpClient.Timeout = smc.timeout
	}

	return smc, nil
}

// Start initiates the HTTP connection to the server. Once Close has run it
// returns ErrTransportClosed, whether or not the transport was started, and
// starts nothing.
func (c *StreamableHTTP) Start(ctx context.Context) error {
	// Close is final: checked before the started fast path, so a transport
	// started and then closed is refused too.
	if err := c.errIfClosed(); err != nil {
		return err
	}
	// Start is idempotent - check if already initialized
	select {
	case <-c.initialized:
		return nil
	default:
	}

	// A session adopted with WithSession is not initialized again, so no
	// initialize opens the gate the listener waits on: it opens here.
	adopted, _ := c.sessionID.Load().(string)
	if adopted != "" {
		c.initializedOnce.Do(func() { close(c.initialized) })
	}

	// For Streamable HTTP, we don't need to establish a persistent connection by default
	if c.getListeningEnabled {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					c.logger.Error("panic in listener goroutine", "panic", r)
				}
			}()
			select {
			case <-c.initialized:
				// Protocol version 2026-07-28 removed the standalone GET
				// stream; server-to-client notifications arrive on a
				// subscriptions/listen response stream instead.
				if c.isModern() {
					return
				}
				ctx, cancel := c.contextAwareOfClientClose(ctx)
				defer cancel()
				c.listenForever(ctx, adopted)
			case <-c.closed:
				return
			case <-ctx.Done():
				return
			}
		}()
	}

	return nil
}

// Close closes the all the HTTP connections to the server.
//
// Only the first call sends the session DELETE and waits for it. A call at
// the same time, or one made from inside the first (a header func or token
// store that calls Close), returns once the first has taken the session,
// without waiting for the DELETE.
//
// Close and publishSessionID decide under sessionMu which of them ends a
// session. closed is set before Close takes the lock, so a session published
// before Close's critical section is ended here, and one that arrives after
// it is ended by its publisher.
func (c *StreamableHTTP) Close() error {
	sessionID := ""
	c.closeOnce.Do(func() {
		// Cancel all in-flight requests
		c.closeTransport()
		c.queueMu.Lock()
		close(c.drained)
		c.queueMu.Unlock()
		// The answers queued before Close go out before the session ends.
		c.awaitReaderAnswers()

		// The session ID is forgotten whatever the protocol version, which
		// may have changed since the ID was published.
		c.sessionMu.Lock()
		sessionID = c.sessionID.Load().(string)
		c.sessionID.Store("")
		c.sessionMu.Unlock()
	})
	// The DELETE goes out after the lock is released, never under it, and
	// after the once, so a header func or token store that calls Close
	// finds it done; on protocol version 2026-07-28, which removed
	// protocol-level sessions, none goes out.
	c.deleteSession(sessionID)
	return nil
}

// closeAuthLookupTimeout bounds the token lookup of the session DELETE,
// within the DELETE's own budget.
const closeAuthLookupTimeout = 2 * time.Second

// deleteSession ends sessionID on the server with a DELETE, best effort: a
// failure is logged. It does nothing for an empty ID, or on protocol version
// 2026-07-28, which removed protocol-level sessions and DELETE with them.
func (c *StreamableHTTP) deleteSession(sessionID string) {
	if sessionID == "" || c.isModern() {
		return
	}
	// notify server session closed
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.target, nil)
	if err != nil {
		c.logger.Error("failed to create close request", "err", err)
		return
	}
	req.Header.Set(HeaderKeySessionID, sessionID)
	// Set protocol version header if negotiated
	if v := c.protocolVersion.Load(); v != nil {
		if version, ok := v.(string); ok && version != "" {
			req.Header.Set(HeaderKeyProtocolVersion, version)
		}
	}
	// The DELETE carries what every other request of the session carries, in
	// the same order: a server that authorizes each request would refuse it
	// otherwise, and leave the session open.
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}

	// Set custom Host header if provided
	if c.host != "" {
		req.Host = c.host
	}
	// The token goes as on any request, never to a proxy that reads it in
	// clear; its lookup, which may refresh it, is bounded so Close is not
	// held by a token endpoint. Without a token the DELETE goes out anyway.
	if c.oauthHandler != nil && !tokenProxiedInClear(c.httpClient, req) {
		lookupCtx, cancelLookup := context.WithTimeout(ctx, closeAuthLookupTimeout)
		authHeader, err := c.oauthHandler.authorizationHeader(lookupCtx, c.oauthRecipient)
		cancelLookup()
		if err != nil {
			c.logger.Error("failed to get authorization header for close request", "err", err)
		} else {
			req.Header.Set("Authorization", authHeader)
		}
	}
	if c.headerFunc != nil {
		for k, v := range c.headerFunc(ctx) {
			req.Header.Set(k, v)
		}
	}
	res, err := c.httpClient.Do(req)
	if err != nil {
		c.logger.Error("failed to send close request", "err", err)
		return
	}
	releaseResponse(cancel, res)
}

// publishSessionID publishes the session ID an initialize response brought,
// and reports whether it did. Once Close has begun it ends the session on
// the server instead, after releasing the lock. The check and the store sit
// under sessionMu, which Close holds while it takes the session it ends, so
// a session is ended once whichever comes first.
func (c *StreamableHTTP) publishSessionID(sessionID string) bool {
	c.sessionMu.Lock()
	select {
	case <-c.closed:
		c.sessionMu.Unlock()
		c.deleteSession(sessionID)
		return false
	default:
	}
	c.sessionID.Store(sessionID)
	c.sessionMu.Unlock()
	return true
}

// giveBackSessionID gives back the session ID an initialize published, when
// the initialize gets no answer of its own. Once Close has begun, Close may
// not have taken the session yet and would find it gone, so the session is
// ended here instead, after releasing the lock. The check and the swap sit
// under sessionMu, as in publishSessionID, so a session Close has taken
// already is not ended twice.
func (c *StreamableHTTP) giveBackSessionID(sessionID string) {
	c.sessionMu.Lock()
	end := false
	if c.sessionID.CompareAndSwap(sessionID, "") {
		select {
		case <-c.closed:
			end = true
		default:
		}
	}
	c.sessionMu.Unlock()
	if end {
		c.deleteSession(sessionID)
	}
}

// SetProtocolVersion sets the negotiated protocol version for this connection.
func (c *StreamableHTTP) SetProtocolVersion(version string) {
	c.protocolVersion.Store(version)
}

// markConnected records what a successful initialize or server/discover
// response establishes: the initialization gate, and the session a GET
// stream follows (session, the ID the response's headers left in place). A
// response carrying a JSON-RPC error establishes nothing: a server predating
// server/discover answers the probe with one, and the gate must stay shut
// so the caller can fall back to the initialize handshake; a refused
// initialize leaves the transport as it was, and gives back the session ID
// its headers carried (sessionID), which SendRequest took before the body.
func (c *StreamableHTTP) markConnected(request JSONRPCRequest, response *JSONRPCResponse, sessionID, session string) {
	switch request.Method {
	case string(mcp.MethodInitialize), string(mcp.MethodServerDiscover):
	default:
		return
	}
	if response.Error != nil {
		if sessionID != "" {
			c.sessionID.CompareAndSwap(sessionID, "")
		}
		return
	}
	c.initializedOnce.Do(func() {
		close(c.initialized)
	})
	c.markSessionStarted(request, response, session)
}

// currentSession returns the session ID to send with a request, and whether
// the session has ended.
func (c *StreamableHTTP) currentSession() (string, bool) {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	sessionID, _ := c.sessionID.Load().(string)
	return sessionID, c.sessionEnded != nil
}

// endSession records that the server no longer knows sessionID: the caller
// has to start a new session.
func (c *StreamableHTTP) endSession(sessionID string) {
	if sessionID == "" {
		return
	}
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if c.sessionID.CompareAndSwap(sessionID, "") && c.sessionEnded == nil {
		c.sessionEnded = make(chan struct{})
	}
}

// startsConnection reports whether request starts a new connection, and so
// may go out after the session has ended: initialize, or server/discover on
// 2026-07-28, which has no session.
func (c *StreamableHTTP) startsConnection(request JSONRPCRequest) bool {
	return request.Method == string(mcp.MethodInitialize) ||
		request.Method == string(mcp.MethodServerDiscover) && c.isModern()
}

// markSessionStarted records that a request that starts a new connection
// succeeded, leaving session as the session ID: requests go out again, and a
// GET stream connected on another session reconnects on this one. If the
// session ID has changed since, as when this session has ended already, it
// does nothing.
func (c *StreamableHTTP) markSessionStarted(request JSONRPCRequest, response *JSONRPCResponse, session string) {
	if !c.startsConnection(request) || response.Error != nil {
		return
	}
	if c.testHookSessionStarted != nil {
		c.testHookSessionStarted()
	}
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if current, _ := c.sessionID.Load().(string); current != session {
		return
	}
	if c.sessionEnded != nil {
		close(c.sessionEnded)
		c.sessionEnded = nil
	}
	if c.listenCancel != nil && c.listenSession != session {
		c.listenCancel()
	}
}

// listenOn waits while the session has ended, then records cancel as the way
// to end the GET stream's next connection, and returns the session that
// connection uses. It returns false if ctx ends first.
func (c *StreamableHTTP) listenOn(ctx context.Context, cancel context.CancelFunc) (string, bool) {
	for {
		c.sessionMu.Lock()
		ended := c.sessionEnded
		if ended == nil {
			c.listenSession, _ = c.sessionID.Load().(string)
			c.listenCancel = cancel
			session := c.listenSession
			c.sessionMu.Unlock()
			return session, true
		}
		c.sessionMu.Unlock()
		select {
		case <-ended:
		case <-ctx.Done():
			return "", false
		}
	}
}

// listenDone forgets the GET stream's connection once it is over.
func (c *StreamableHTTP) listenDone() {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	c.listenSession = ""
	c.listenCancel = nil
}

// negotiatedProtocolVersion returns the protocol version in effect, or "" when
// none has been negotiated yet.
func (c *StreamableHTTP) negotiatedProtocolVersion() string {
	if v := c.protocolVersion.Load(); v != nil {
		if version, ok := v.(string); ok {
			return version
		}
	}
	return ""
}

// isModern reports whether this connection uses the stateless protocol core
// introduced in 2026-07-28, where the transport carries no session state.
func (c *StreamableHTTP) isModern() bool {
	return mcp.IsModernProtocol(c.negotiatedProtocolVersion())
}

// RequiresLegacyProtocol reports whether this transport has been configured in
// a way that only protocol versions before 2026-07-28 can satisfy.
//
// Continuous listening depends on the standalone GET stream, which that
// revision removed, so a transport using it must stay on a legacy version.
func (c *StreamableHTTP) RequiresLegacyProtocol() bool {
	return c.getListeningEnabled
}

// SendRequest sends a JSON-RPC request to the server and waits for a response.
// Returns the raw JSON response message or an error if the request fails.
// Once Close has run it sends nothing and returns ErrTransportClosed; a
// request Close cuts short fails with an error that is ErrTransportClosed
// and wraps the failure Close caused.
func (c *StreamableHTTP) SendRequest(
	ctx context.Context,
	request JSONRPCRequest,
) (*JSONRPCResponse, error) {
	if err := c.errIfClosed(); err != nil {
		return nil, err
	}
	response, err := c.sendRequest(ctx, request)
	return response, c.closedError(err)
}

// sendRequest is SendRequest once the transport is known to be open.
func (c *StreamableHTTP) sendRequest(
	ctx context.Context,
	request JSONRPCRequest,
) (*JSONRPCResponse, error) {
	// Marshal request
	requestBody, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	ctx, cancel := c.contextAwareOfClientClose(ctx)

	// After the session has ended, only the requests that start a new
	// connection go out.
	resp, sent, err := c.sendHTTP(ctx, http.MethodPost, bytes.NewReader(requestBody), "application/json, text/event-stream", request.Header, c.startsConnection(request), nil, nil)
	if err != nil {
		releaseResponse(cancel, resp)
		return nil, fmt.Errorf("failed to send request: %w", err)
	}

	// Only proceed if we have a valid response.
	if resp == nil {
		cancel()
		return nil, errors.New("failed to send request: no response received")
	}
	// Cancel the context before closing the body. On HTTP/2, Close() blocks in a
	// select on cs.donec (stream cleanup) or cs.ctx.Done() (context cancellation).
	// If cc.wmu is contended, cs.donec may never close, making ctx.Done() the only
	// exit path. Canceling first guarantees Close() returns promptly.
	release := releaseResponse
	defer func() { release(cancel, resp) }()

	// Check if we got an error response
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		if resp.StatusCode == http.StatusUnauthorized || insufficientScope(resp, c.oauthHandler) {
			return nil, authorizationError(resp, c.oauthHandler, c.oauthRecipient)
		}

		// A JSON-RPC error in the body is the answer, whatever the status, if
		// it answers this request. Any other JSON body, a gateway's or a
		// framework's error object, is no answer: the status is reported.
		var errResponse JSONRPCResponse
		body, _ := readErrorBody(resp.Body)
		if isJSONRPCErrorBody(body) {
			if err := json.Unmarshal(body, &errResponse); err == nil && errResponse.Error != nil && answers(request, &errResponse) == nil {
				return &errResponse, nil
			}
		}
		// Per the MCP spec's backwards compatibility section: a 4xx to an
		// initialize POST (404, 405) whose body is not a JSON-RPC error means
		// the server likely only supports the legacy HTTP+SSE transport.
		if request.Method == string(mcp.MethodInitialize) && resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return nil, ErrLegacySSEServer
		}
		return nil, fmt.Errorf("request failed with status %d: %s", resp.StatusCode, body)
	}

	// The session ID of an initialize response is in its headers, so it is
	// taken before the body, which a server may stream and hold: a GET
	// stream reconnecting meanwhile follows it. A refused initialize gives
	// it back (markConnected). One that arrives after Close is not
	// published but ended, and the response is still the answer.
	sessionID := ""
	if request.Method == string(mcp.MethodInitialize) {
		if sessionID = resp.Header.Get(HeaderKeySessionID); sessionID != "" && !c.publishSessionID(sessionID) {
			sessionID = ""
		}
	}
	// The session ID this response leaves in place, for markSessionStarted:
	// read now, since the session may end while the body is still coming.
	session, _ := c.sessionID.Load().(string)
	// An initialize that gets no answer of its own gives back the session ID
	// its headers carried, as a refused one does, or ends it once Close has
	// begun (giveBackSessionID).
	unanswered := func(err error) (*JSONRPCResponse, error) {
		if sessionID != "" {
			c.giveBackSessionID(sessionID)
		}
		return nil, err
	}

	// Handle different response types
	switch mediaTypeOf(resp.Header.Get("Content-Type")) {
	case "application/json":
		// Single response. One whose stated length is over the bound fails
		// without being decoded, and only releaseResponse's bounded drain
		// may read it; any other is read up to the bound, as the length
		// stated is not trusted to end it: a RoundTripper may state less
		// than it delivers. A response refused over the bound is still the
		// request's one response, so its error is marked as one: the work is
		// finished, and the request is not cancelled.
		if c.maxMessageBytes > 0 && resp.ContentLength > c.maxMessageBytes {
			return unanswered(jsonrpc.MarkResponseRefused(fmt.Errorf("failed to decode response: %w", ErrMessageTooLarge)))
		}
		var response JSONRPCResponse
		if err := decodeBounded(resp.Body, c.maxMessageBytes, &response); err != nil {
			err = fmt.Errorf("failed to decode response: %w", err)
			if errors.Is(err, ErrMessageTooLarge) {
				err = jsonrpc.MarkResponseRefused(err)
			}
			return unanswered(err)
		}
		if err := answers(request, &response); err != nil {
			return unanswered(err)
		}

		c.markConnected(request, &response, sessionID, session)
		return &response, nil

	case "text/event-stream":
		// Server is using SSE for streaming responses
		release = releaseUnread
		// Owed under the session sent, or the one an initialize brought.
		owedUnder := sent
		if sessionID != "" {
			owedUnder = sessionID
		}
		sseResponse, err := c.handleSSEResponse(ctx, resp.Body, &request.ID, owedUnder)
		if err != nil || sseResponse == nil {
			return unanswered(err)
		}
		c.markConnected(request, sseResponse, sessionID, session)
		return sseResponse, nil

	default:
		return nil, fmt.Errorf("unexpected content type: %s", resp.Header.Get("Content-Type"))
	}
}

// sendHTTP sends an HTTP request to the server under the current session,
// which it returns. Once the session has ended, it refuses to, unless
// startsSession is set. A message owed under a session goes out only under
// owedUnder, checked and sent from one read, else errSessionNotCurrent.
//
// A 404 that ends the session returns ErrSessionTerminated with the response,
// its body still open: the caller ends the request's context and then closes
// it, with releaseResponse, as for any other response. post, an answer's, is
// traced from the request at Do, not on ctx, which the header function, an
// OAuth refresh and the proxy check get; later hops and a CheckRedirect see
// it once it has begun. The first byte of any request the caller's transport
// (a wrapping RoundTripper, a Proxy or dial func) makes on its context, or
// one derived from it, begins it too, so a cut spares it (cutPost).
func (c *StreamableHTTP) sendHTTP(
	ctx context.Context,
	method string,
	body io.Reader,
	acceptType string,
	header http.Header,
	startsSession bool,
	owedUnder *string,
	post *answerPost,
) (resp *http.Response, session string, err error) {
	sessionID, ended := c.currentSession()
	if ended && !startsSession {
		return nil, "", ErrSessionTerminated
	}
	if owedUnder != nil && *owedUnder != sessionID {
		return nil, "", errSessionNotCurrent
	}

	req, err := http.NewRequestWithContext(ctx, method, c.target, body)
	if err != nil {
		return nil, "", fmt.Errorf("failed to create request: %w", err)
	}

	// request headers; cloned because the transport headers below must not
	// leak into (or race on) the caller's map
	if header != nil {
		req.Header = header.Clone()
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", acceptType)
	// Protocol version 2026-07-28 retired the session header: a modern client
	// neither sends nor stores one (SEP-2567).
	sentSession := ""
	if sessionID != "" && !c.isModern() {
		sentSession = sessionID
		req.Header.Set(HeaderKeySessionID, sessionID)
	}
	// The negotiated version fills in the header on a request without one;
	// a request that carries its era's version keeps it.
	if req.Header.Get(HeaderKeyProtocolVersion) == "" {
		if v := c.protocolVersion.Load(); v != nil {
			if version, ok := v.(string); ok && version != "" {
				req.Header.Set(HeaderKeyProtocolVersion, version)
			}
		}
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}

	// Set custom Host header if provided
	if c.host != "" {
		req.Host = c.host
	}

	// Add OAuth authorization if configured, unless a proxy would read it in
	// clear, checked before the token is read and maybe refreshed.
	if c.oauthHandler != nil {
		if tokenProxiedInClear(c.httpClient, req) {
			return nil, "", errTokenProxied(req)
		}
		authHeader, err := c.oauthHandler.authorizationHeader(ctx, c.oauthRecipient)
		if err != nil {
			// If we get an authorization error, return a specific error that can be handled by the client
			if errors.Is(err, ErrOAuthAuthorizationRequired) {
				return nil, "", &OAuthAuthorizationRequiredError{
					Handler: c.oauthHandler,
					AuthorizationRequiredError: AuthorizationRequiredError{
						ResourceMetadataURL: "", // No response available in this code path
					},
				}
			}
			return nil, "", fmt.Errorf("failed to get authorization header: %w", err)
		}
		req.Header.Set("Authorization", authHeader)
	}

	if c.headerFunc != nil {
		for k, v := range c.headerFunc(ctx) {
			req.Header.Set(k, v)
		}
	}

	if post != nil {
		req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotFirstResponseByte: post.gotFirstResponseByte}))
		defer close(post.returned)
	}
	resp, err = c.httpClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("failed to send request: %w", err)
	}

	// Before protocol version 2026-07-28 a 404 means the server no longer
	// knows the session. On 2026-07-28 there are no sessions: a 404 is a
	// method the server does not implement, and its JSON-RPC body is the
	// answer, which the caller reads like any other error status.
	if resp.StatusCode == http.StatusNotFound && !c.isModern() {
		// A 404 for the GET stream may only mean that the server doesn't
		// offer it, so listenForever decides.
		if method != http.MethodGet {
			c.endSession(sentSession)
		}
		// A 404 to initialize is answered by its body, which the caller
		// reads: a JSON-RPC error, or the sign of a legacy HTTP+SSE server.
		if startsSession {
			return resp, sessionID, nil
		}
		return resp, sessionID, ErrSessionTerminated
	}

	return resp, sessionID, nil
}

// maxDrainBytes and maxDrainTime bound releaseResponse's read of a body left
// unread, as net/http bounds its own drain on Close.
const (
	maxDrainBytes = 256 << 10
	maxDrainTime  = 50 * time.Millisecond
)

// drainReaders keeps the readers releaseResponse bounds its read through,
// one per release and empty between, so that bounding it allocates none:
// io.CopyN would allocate its LimitedReader for every release.
var drainReaders = sync.Pool{New: func() any { return new(io.LimitedReader) }}

// releaseResponse ends a request's context and then closes its response body,
// in that order: on HTTP/2 a body's Close can wait until the context ends.
// Ending the context first stops net/http draining what is left of the body,
// so a short body of known length is read to its end before, for at most
// maxDrainTime, and its HTTP/1.1 connection serves the next request. The
// length stated is not trusted to end the read, as a RoundTripper may state
// less than it delivers: no more than maxDrainBytes is read, through a
// reader from drainReaders. A body handed to an SSE reader is released with
// releaseUnread instead. resp may be nil.
func releaseResponse(cancel context.CancelFunc, resp *http.Response) {
	if resp != nil && resp.ContentLength > 0 && resp.ContentLength <= maxDrainBytes {
		timer := time.AfterFunc(maxDrainTime, cancel)
		lr := drainReaders.Get().(*io.LimitedReader)
		lr.R, lr.N = resp.Body, maxDrainBytes
		_, _ = io.Copy(io.Discard, lr)
		lr.R = nil
		drainReaders.Put(lr)
		timer.Stop()
	}
	cancel()
	if resp != nil {
		_ = resp.Body.Close()
	}
}

// releaseUnread ends a request's context and then closes its response body
// without reading it: the body went to an SSE reader, which may still be
// reading it.
func releaseUnread(cancel context.CancelFunc, resp *http.Response) {
	cancel()
	_ = resp.Body.Close()
}

// SendNotification sends a JSON-RPC notification to the server without expecting a response.
// Once Close has run it sends nothing and returns ErrTransportClosed; a
// notification Close cuts short fails with an error that is
// ErrTransportClosed and wraps the failure Close caused.
func (c *StreamableHTTP) SendNotification(ctx context.Context, notification mcp.JSONRPCNotification) error {
	if err := c.errIfClosed(); err != nil {
		return err
	}
	return c.closedError(c.sendNotification(ctx, notification))
}

// sendNotification is SendNotification once the transport is known to be
// open.
func (c *StreamableHTTP) sendNotification(ctx context.Context, notification mcp.JSONRPCNotification) error {
	// Marshal request
	requestBody, err := json.Marshal(notification)
	if err != nil {
		return fmt.Errorf("failed to marshal notification: %w", err)
	}

	// Create HTTP request
	ctx, cancel := c.contextAwareOfClientClose(ctx)

	resp, _, err := c.sendHTTP(ctx, http.MethodPost, bytes.NewReader(requestBody), "application/json, text/event-stream", nil, false, nil, nil)
	if err != nil {
		releaseResponse(cancel, resp)
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer releaseResponse(cancel, resp)

	switch {
	case resp.StatusCode == http.StatusOK, resp.StatusCode == http.StatusAccepted, resp.StatusCode == http.StatusNoContent:
		return nil
	case resp.StatusCode == http.StatusUnauthorized, insufficientScope(resp, c.oauthHandler):
		return authorizationError(resp, c.oauthHandler, c.oauthRecipient)
	default:
		body, _ := readErrorBody(resp.Body)
		return fmt.Errorf(
			"notification failed with status %d: %s",
			resp.StatusCode,
			body,
		)
	}
}

// SetNotificationHandler sets the handler for incoming JSON-RPC notifications.
func (c *StreamableHTTP) SetNotificationHandler(handler func(mcp.JSONRPCNotification)) {
	c.notifyMu.Lock()
	defer c.notifyMu.Unlock()
	c.notificationHandler = handler
}

// SetRequestHandler sets the handler for incoming requests from the server.
func (c *StreamableHTTP) SetRequestHandler(handler RequestHandler) {
	c.requestMu.Lock()
	defer c.requestMu.Unlock()
	c.requestHandler = handler
}

// GetSessionId returns the current StreamableHTTP session ID.
func (c *StreamableHTTP) GetSessionId() string {
	return c.sessionID.Load().(string)
}

// GetOAuthHandler returns the OAuth handler if configured
func (c *StreamableHTTP) GetOAuthHandler() *OAuthHandler {
	return c.oauthHandler
}

// IsOAuthEnabled returns true if OAuth is enabled
func (c *StreamableHTTP) IsOAuthEnabled() bool {
	return c.oauthHandler != nil
}

func (c *StreamableHTTP) contextAwareOfClientClose(ctx context.Context) (context.Context, context.CancelFunc) {
	newCtx, cancel := context.WithCancel(ctx)
	// Close cancels the request without a goroutine to watch for it, and
	// the request's end lets go of the watch.
	stop := context.AfterFunc(c.closing, cancel)
	return newCtx, func() {
		stop()
		cancel()
	}
}

// answers says whether response is request's answer: it carries the request's
// id, or a null one on an error, the server saying it could not read the id
// (JSON-RPC 2.0, section 5).
func answers(request JSONRPCRequest, response *JSONRPCResponse) error {
	if response.ID.IsNil() {
		if response.Error == nil {
			return fmt.Errorf("response should contain RPC id: %v", response)
		}
		return nil
	}
	if response.ID.String() != request.ID.String() {
		got, _ := json.Marshal(response.ID)
		want, _ := json.Marshal(request.ID)
		return fmt.Errorf("the response answers request %s, not %s", got, want)
	}
	return nil
}

// isJSONRPCErrorBody says whether body is a JSON-RPC error message: version
// "2.0" and an error with a numeric code and a string message. Member names
// are matched exactly, where json.Unmarshal into a struct ignores case, so a
// body that only resembles one is not taken for an answer.
func isJSONRPCErrorBody(body []byte) bool {
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		return false
	}
	var version string
	if err := json.Unmarshal(msg["jsonrpc"], &version); err != nil || version != mcp.JSONRPC_VERSION {
		return false
	}
	var errObj map[string]json.RawMessage
	if err := json.Unmarshal(msg["error"], &errObj); err != nil {
		return false
	}
	var code *int
	if err := json.Unmarshal(errObj["code"], &code); err != nil || code == nil {
		return false
	}
	var message *string
	if err := json.Unmarshal(errObj["message"], &message); err != nil || message == nil {
		return false
	}
	return true
}

// errIfClosed returns ErrTransportClosed once Close has begun, and nil
// before.
func (c *StreamableHTTP) errIfClosed() error {
	select {
	case <-c.closed:
		return ErrTransportClosed
	default:
		return nil
	}
}

// closedError is the error of a send that failed: once Close has begun, an
// error that is ErrTransportClosed and wraps err, as Close ends every request
// in flight; before, err as it is. A nil err stays nil: a response that
// arrived is the answer, whenever Close came.
func (c *StreamableHTTP) closedError(err error) error {
	if err == nil {
		return nil
	}
	select {
	case <-c.closed:
		return fmt.Errorf("%w: %w", ErrTransportClosed, err)
	default:
		return err
	}
}

// mediaTypeOf returns the media type contentType names, as
// mime.ParseMediaType reads it, a parameter it cannot read ignored. The two
// types a server answers with are taken as they are, with nothing parsed; any
// other spelling, with parameters or in capitals, is parsed.
func mediaTypeOf(contentType string) string {
	switch contentType {
	case "application/json", "text/event-stream":
		return contentType
	}
	mediaType, _, _ := mime.ParseMediaType(contentType)
	return mediaType
}
