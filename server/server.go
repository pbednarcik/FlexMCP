// Package server provides MCP (Model Context Protocol) server implementations.
package server

import (
	"container/list"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/pbednarcik/flexmcp/tracing"
)

// ServerOption is a function that configures an MCPServer.
type ServerOption func(*MCPServer)

// ResourceHandlerFunc is a function that returns resource contents.
type ResourceHandlerFunc func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error)

// ResourceTemplateHandlerFunc is a function that returns a resource template.
type ResourceTemplateHandlerFunc func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error)

// PromptHandlerFunc handles prompt requests with given arguments.
type PromptHandlerFunc func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error)

// ToolHandlerFunc handles tool calls with given arguments.
type ToolHandlerFunc func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error)

// TaskToolHandlerFunc handles tool calls that execute asynchronously.
// It returns immediately with task creation info; the actual result is
// retrieved later via tasks/result.
type TaskToolHandlerFunc func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error)

// ToolHandlerMiddleware is a middleware function that wraps a ToolHandlerFunc.
type ToolHandlerMiddleware func(ToolHandlerFunc) ToolHandlerFunc

// TaskToolHandlerMiddleware wraps a TaskToolHandlerFunc, as
// ToolHandlerMiddleware wraps a ToolHandlerFunc. A task tool's handler
// returns task creation info, so the tool middlewares, whose chain carries
// a CallToolResult, cannot wrap it: the task tools have a chain of their
// own, see UseForTaskTools.
type TaskToolHandlerMiddleware func(TaskToolHandlerFunc) TaskToolHandlerFunc

// ResourceHandlerMiddleware is a middleware function that wraps a ResourceHandlerFunc.
type ResourceHandlerMiddleware func(ResourceHandlerFunc) ResourceHandlerFunc

// ToolFilterFunc is a function that filters tools based on context, typically
// using session information. Filters are applied both when listing tools
// (tools/list) and when calling tools (tools/call), so a filtered-out tool
// cannot be discovered or invoked. During tools/call, filters receive only the
// requested tool to keep the call-time access check off the full-list hot path.
// On a 2026-07-28 request tools/list filters see copies of the tools without
// execution, and without the task tools and the tools that require a task.
type ToolFilterFunc func(ctx context.Context, tools []mcp.Tool) []mcp.Tool

// PromptHandlerMiddleware is a middleware function that wraps a PromptHandlerFunc.
type PromptHandlerMiddleware func(PromptHandlerFunc) PromptHandlerFunc

// PromptFilterFunc is a function that filters prompts based on context,
// typically using session information. Filters are applied both when listing
// prompts (prompts/list) and when retrieving prompts (prompts/get), so a
// filtered-out prompt cannot be discovered or accessed. During prompts/get,
// filters receive only the requested prompt to keep the get-time access check
// off the full-list hot path.
type PromptFilterFunc func(ctx context.Context, prompts []mcp.Prompt) []mcp.Prompt

// ServerTool combines a Tool with its ToolHandlerFunc.
type ServerTool struct {
	Tool    mcp.Tool
	Handler ToolHandlerFunc

	// ArgumentsOnDemand, when true, leaves a call's arguments undecoded until
	// the handler asks for them. Params.Arguments is nil; GetArguments, and
	// every Get*, Require* and ParseArgument helper built on it, decodes
	// RawArguments the first time one is called, into one map per call that
	// every copy of the request shares and that holds what Params.Arguments
	// would have held. A handler that reads its arguments only through those
	// getters, BindArguments or RawArguments, as one from NewTypedToolHandler
	// or NewStructuredToolHandler does, works unchanged and does not pay for a
	// map it may never read. One that reads every argument through the getters
	// gains nothing: the map is built all the same, plus a scan of the numbers
	// that gives a malformed call the error it gets without the opt-in.
	//
	// Code that reads Params.Arguments itself sees nil for this tool's calls:
	// the handler, tool handler middlewares, and the hooks before and after
	// the call. It must call GetArguments instead. A hook that assigns
	// Params.Arguments a non-nil value wins: the getters and input validation
	// read it. One that assigns nil does not, nil being what the field holds:
	// they read the arguments as sent. Bytes a hook sets in RawArguments, in
	// place of those sent or where none were, are left to the getters too,
	// Params.Arguments nil. A hook that clears RawArguments leaves the map the
	// getters read in Params.Arguments once the hooks before the call ran, as
	// for a tool that reads its arguments at once, unless it wrote into the
	// bytes sent before any getter read them: the call then has no arguments,
	// the bytes sent being gone. RawArguments, BindArguments,
	// GetRawArguments, input validation and the error a call with malformed
	// arguments gets are unchanged. A call decoded before its tool opted in,
	// as when the tool is registered again with the opt-in during the call,
	// keeps its decoded arguments: its handler sees Params.Arguments filled.
	ArgumentsOnDemand bool

	// SkipInputValidation, when true, leaves this tool's calls unvalidated by
	// the server even with input validation on: its handler takes on the duty
	// to validate them (Tools.md row 23), as with an input validation handler
	// that proceeds, and the input validation handler is never called for
	// them. Its schema is still compiled at registration. It holds on the
	// synchronous path and on the task path of the 2025-11-25 protocol
	// version, wherever validation is placed, and for this tool alone; a task
	// tool, which has no ServerTool, is validated.
	SkipInputValidation bool
}

// ServerTaskTool combines a Tool with its TaskToolHandlerFunc.
type ServerTaskTool struct {
	Tool    mcp.Tool
	Handler TaskToolHandlerFunc
}

// ServerPrompt combines a Prompt with its handler function.
type ServerPrompt struct {
	Prompt  mcp.Prompt
	Handler PromptHandlerFunc
}

// ServerResource combines a Resource with its handler function.
type ServerResource struct {
	Resource mcp.Resource
	Handler  ResourceHandlerFunc
}

// ServerResourceTemplate combines a ResourceTemplate with its handler function.
type ServerResourceTemplate struct {
	Template mcp.ResourceTemplate
	Handler  ResourceTemplateHandlerFunc
}

// serverKey is the context key for storing the server instance
type serverKey struct{}

// ServerFromContext retrieves the MCPServer instance from a context
func ServerFromContext(ctx context.Context) *MCPServer {
	if srv, ok := ctx.Value(serverKey{}).(*MCPServer); ok {
		return srv
	}
	return nil
}

// NotificationHandlerFunc handles incoming notifications.
type NotificationHandlerFunc func(ctx context.Context, notification mcp.JSONRPCNotification)

// MCPServer implements a Model Context Protocol server that can handle various types of requests
// including resources, prompts, and tools. Build one with [NewMCPServer]: the zero value is not usable.
type MCPServer struct {
	// Separate mutexes for different resource types
	resourcesMu            sync.RWMutex
	resourceMiddlewareMu   sync.RWMutex
	promptsMu              sync.RWMutex
	toolsMu                sync.RWMutex
	toolMiddlewareMu       sync.RWMutex
	promptMiddlewareMu     sync.RWMutex
	notificationHandlersMu sync.RWMutex
	capabilitiesMu         sync.RWMutex
	toolFiltersMu          sync.RWMutex
	promptFiltersMu        sync.RWMutex
	tasksMu                sync.RWMutex

	name              string
	version           string
	implementation    mcp.Implementation
	serverInfo        any // serverImplementation boxed once, for result _meta
	instructions      string
	resources         map[string]resourceEntry
	resourceTemplates map[string]resourceTemplateEntry
	// resourceTemplateOrder counts the templates registered, under
	// resourcesMu: among templates matching a URI, the earlier registered
	// wins between equal literal prefixes.
	resourceTemplateOrder uint64
	prompts               map[string]mcp.Prompt
	promptHandlers        map[string]PromptHandlerFunc
	// tools holds each registered tool once, behind a pointer nothing writes
	// through once it is stored: a task origin shares it, and a registration
	// of the name stores a new one.
	tools     map[string]*ServerTool
	taskTools map[string]ServerTaskTool
	// argumentsOnDemand is set, for good, once a tool registered with
	// ServerTool.ArgumentsOnDemand: until then a tools/call is decoded as
	// json.Unmarshal decodes it, with no tool lookup. readsArgumentsOnDemand
	// is set, under toolsMu, before it.
	argumentsOnDemand      atomic.Bool
	readsArgumentsOnDemand func(name string) bool
	// userToolMiddlewares counts the tool and task tool middlewares added
	// by the user, which can see a call's arguments and change them
	// (callArgumentsSeen), or hand down a request they built (rejoining); the
	// server's own, WithRecovery, WithLogger and WithTracer, change nothing
	// and are not counted.
	userToolMiddlewares        atomic.Int32
	toolHandlerMiddlewares     []ToolHandlerMiddleware
	taskToolHandlerMiddlewares []TaskToolHandlerMiddleware
	resourceHandlerMiddlewares []ResourceHandlerMiddleware
	promptHandlerMiddlewares   []PromptHandlerMiddleware
	toolFilters                []ToolFilterFunc
	promptFilters              []PromptFilterFunc
	notificationHandlers       map[string]NotificationHandlerFunc
	promptCompletionProvider   PromptCompletionProvider
	resourceCompletionProvider ResourceCompletionProvider
	capabilities               serverCapabilities
	// served holds a bit for each capability group in capabilities, set
	// with it: the dispatch gate reads it without capabilitiesMu.
	served     atomic.Uint32
	cacheHints map[mcp.MCPMethod]cacheHints
	// toolHeaderBindings holds each registered tool's x-mcp-header bindings,
	// extracted once at registration so a tools/call never re-reads the input
	// schema. Keyed like tools and taskTools and kept in step with them under
	// toolsMu.
	toolHeaderBindings map[string][]headerBinding
	// toolInputSchemas holds, with input validation on, each registered
	// tool's input schema as registration compiled it, nil for a tool with
	// none, so a validated tools/call neither marshals nor hashes the schema
	// again. Keyed and kept like toolHeaderBindings.
	toolInputSchemas map[string]*cachedToolSchema
	// toolOutputSchemas holds, with output validation on, each registered
	// tool's output schema as registration compiled it, nil for a tool with
	// none, so a call validates its result without a cache lookup that could
	// outlive the tool. Keyed and kept like toolHeaderBindings.
	toolOutputSchemas   map[string]*jsonschema.Schema
	paginationLimit     *int
	toolResultSizeLimit int
	sessions            sync.Map
	listenSessions      sync.Map // see registerListenSession
	listChanges         listChangeCounts
	// testHookListen, nil outside tests, runs in subscriptions/listen at
	// "gap", once the acknowledgement is queued and before the stream is
	// recorded, at "established", once any list change missed is sent, and
	// at "ended", once the stream's request is over and before it returns.
	testHookListen func(stage string)
	// testHookCancel, nil outside tests, runs in a cancel by notification
	// once it has found the request and before it cancels it.
	testHookCancel func()
	// streamsOwed holds the requests (*inflightRequest) that owe a session
	// of a type that is not the server's own the close of a stream; see
	// outsideStream.
	streamsOwed sync.Map
	// testHookSendToStream, nil outside tests, runs in sendToStream on one
	// of the server's own sessions once the streams are read and before
	// anything is sent.
	testHookSendToStream func()
	// testHookBroadcast, nil outside tests, runs in a broadcast, and in
	// SendNotificationToSpecificClient, at "started", once a list change
	// counts itself started and before the sessions are read, and at
	// "delivered", once they are and before it counts itself finished.
	testHookBroadcast        func(stage string)
	hooks                    *Hooks
	taskHooks                *TaskHooks
	tasks                    map[string]*taskEntry
	expiredTasks             map[string]*taskTombstone    // Recently expired task IDs; see maxTaskTombstones
	tombstones               list.List                    // *taskTombstone of expiredTasks, the oldest at the front
	endedTasks               list.List                    // *taskEntry ended and kept, the one that ended first at the front; see maxEndedTasks
	maxConcurrentTasks       *int                         // The limit of WithMaxConcurrentTasks; nil for MemoryTasks' default
	taskTTL                  time.Duration                // The longest a task is kept; see WithTaskTTL
	taskKey                  []byte                       // The secret of WithTaskKey; nil for a random one
	taskCaller               func(context.Context) string // The caller binding of WithTaskCaller; nil binds no one
	taskNamespace            string                       // The namespace of WithTaskNamespace; "" for the server's name
	taskSealer               *taskSealer                  // Mints and checks task ids; built once the options ran
	taskHandler              TaskHandler                  // The Tasks extension's handler; nil without WithTaskHandler
	unboundCallerWarned      sync.Once                    // Logs once that task ids are unbound on an authenticated request
	discoverExtensions       map[string]any               // The extensions server/discover advertises, the tasks entry included; nil to advertise capabilities.extensions as is
	activeTasks              int                          // Tasks whose handler may still be running
	inflightCancels          sync.Map                     // inflightID -> *inflightRequest, the requests in flight
	blockedReports           chan struct{}                // A slot for each blocked-notification report running; see reportBlocked
	droppedBlockedReports    atomic.Int64                 // Blocked-notification reports dropped since the last one admitted
	inputValidator           *inputSchemaValidator
	maxValidatedValues       int
	inputValidationHandler   InputValidationHandler // Answers input validation failures; nil for the default refusal
	validateInChain          bool                   // Input validation runs as the innermost tool handler middleware
	outputValidator          *outputSchemaValidator
	strictInputSchemaDefault bool
	tracer                   tracing.Tracer
	propagator               tracing.Propagator
	metaPropagator           tracing.MetaPropagator
	requestLogger            *slog.Logger
}

// serverCapabilities defines the supported features of the MCP server
type serverCapabilities struct {
	tools        *toolCapabilities
	resources    *resourceCapabilities
	prompts      *promptCapabilities
	logging      *bool
	tasks        *taskCapabilities
	completions  *bool
	experimental map[string]any
	extensions   map[string]any
}

// capabilityGroup is a capability group a request method needs, as a bit of
// MCPServer.served.
type capabilityGroup uint32

const (
	servesLogging capabilityGroup = 1 << iota
	servesResources
	servesPrompts
	servesTools
	servesTasks
	// servesTasksList and servesTasksCancel are the tasks.list and
	// tasks.cancel sub-capabilities, each set only with servesTasks.
	servesTasksList
	servesTasksCancel
	servesCompletions
)

// serves reports whether the server has the capability group: its object in
// capabilities is set, or is being set under capabilitiesMu.
func (s *MCPServer) serves(group capabilityGroup) bool {
	return capabilityGroup(s.served.Load())&group != 0
}

// markServed records that the server has the capability group; whoever sets
// the group's object in capabilities calls it.
func (s *MCPServer) markServed(group capabilityGroup) {
	s.served.Or(uint32(group))
}

// setServed records whether the server has the capability group, for a
// group a later option can turn off again.
func (s *MCPServer) setServed(group capabilityGroup, on bool) {
	if on {
		s.served.Or(uint32(group))
	} else {
		s.served.And(^uint32(group))
	}
}

// resourceCapabilities defines the supported resource-related features
type resourceCapabilities struct {
	listChanged bool
}

// promptCapabilities defines the supported prompt-related features
type promptCapabilities struct {
	listChanged bool
}

// toolCapabilities defines the supported tool-related features
type toolCapabilities struct {
	listChanged bool
}

// taskCapabilities defines the supported task-related features
type taskCapabilities struct {
	list          bool
	cancel        bool
	toolCallTasks bool
}

// NewMCPServer creates a new MCP server instance with the given name, version and options
func NewMCPServer(
	name, version string,
	opts ...ServerOption,
) *MCPServer {
	s := &MCPServer{
		resources:                  make(map[string]resourceEntry),
		resourceTemplates:          make(map[string]resourceTemplateEntry),
		prompts:                    make(map[string]mcp.Prompt),
		promptHandlers:             make(map[string]PromptHandlerFunc),
		tools:                      make(map[string]*ServerTool),
		taskTools:                  make(map[string]ServerTaskTool),
		toolHeaderBindings:         make(map[string][]headerBinding),
		toolInputSchemas:           make(map[string]*cachedToolSchema),
		toolOutputSchemas:          make(map[string]*jsonschema.Schema),
		toolHandlerMiddlewares:     make([]ToolHandlerMiddleware, 0),
		resourceHandlerMiddlewares: make([]ResourceHandlerMiddleware, 0),
		promptHandlerMiddlewares:   make([]PromptHandlerMiddleware, 0),
		name:                       name,
		version:                    version,
		notificationHandlers:       make(map[string]NotificationHandlerFunc),
		tasks:                      make(map[string]*taskEntry),
		expiredTasks:               make(map[string]*taskTombstone),
		promptCompletionProvider:   &DefaultPromptCompletionProvider{},
		resourceCompletionProvider: &DefaultResourceCompletionProvider{},
		capabilities: serverCapabilities{
			tools:       nil,
			resources:   nil,
			prompts:     nil,
			logging:     nil,
			tasks:       nil,
			completions: nil,
		},
		tracer:             tracing.NoopTracer(),
		blockedReports:     make(chan struct{}, maxBlockedReports),
		propagator:         tracing.NoopPropagator(),
		maxValidatedValues: DefaultMaxValidatedValues,
	}

	for _, opt := range opts {
		opt(s)
	}
	if s.inputValidator != nil {
		s.inputValidator.maxValues = s.maxValidatedValues
	}
	// The identity is final once the options ran. Boxed here, every modern
	// result carries it without boxing its own copy: a boxed struct is copied
	// to the heap.
	s.serverInfo = s.serverImplementation()
	namespace := s.taskNamespace
	if namespace == "" {
		namespace = s.name
	}
	s.taskSealer = newTaskSealer(s.taskKey, namespace)
	s.deriveTaskAdvertisement()

	return s
}

// GenerateInProcessSessionID generates a unique session ID for inprocess clients
func (s *MCPServer) GenerateInProcessSessionID() string {
	return GenerateInProcessSessionID()
}

// Register tool capabilities due to a tool being added.  Default to
// listChanged: true, but don't change the value if we've already explicitly
// registered tools.listChanged false. Called with toolsMu held, once a batch
// has passed its checks: capabilitiesMu is never held while toolsMu is taken.
func (s *MCPServer) implicitlyRegisterToolCapabilities() {
	s.implicitlyRegisterCapabilities(
		func() bool { return s.capabilities.tools != nil },
		func() {
			s.capabilities.tools = &toolCapabilities{listChanged: true}
			s.markServed(servesTools)
		},
	)
}

func (s *MCPServer) implicitlyRegisterResourceCapabilities() {
	s.implicitlyRegisterCapabilities(
		func() bool { return s.capabilities.resources != nil },
		func() {
			s.capabilities.resources = &resourceCapabilities{}
			s.markServed(servesResources)
		},
	)
}

func (s *MCPServer) implicitlyRegisterPromptCapabilities() {
	s.implicitlyRegisterCapabilities(
		func() bool { return s.capabilities.prompts != nil },
		func() {
			s.capabilities.prompts = &promptCapabilities{}
			s.markServed(servesPrompts)
		},
	)
}

func (s *MCPServer) implicitlyRegisterCapabilities(check func() bool, register func()) {
	s.capabilitiesMu.RLock()
	if check() {
		s.capabilitiesMu.RUnlock()
		return
	}
	s.capabilitiesMu.RUnlock()

	s.capabilitiesMu.Lock()
	if !check() {
		register()
	}
	s.capabilitiesMu.Unlock()
}

// AddNotificationHandler registers a new handler for incoming notifications
func (s *MCPServer) AddNotificationHandler(
	method string,
	handler NotificationHandlerFunc,
) {
	s.notificationHandlersMu.Lock()
	defer s.notificationHandlersMu.Unlock()
	s.notificationHandlers[method] = handler
}

// serverCapabilitiesSnapshot builds the capability set advertised by this server.
// It is shared by the legacy initialize handshake and the modern
// server/discover RPC, which leaves the tasks capability out.
func (s *MCPServer) serverCapabilitiesSnapshot() mcp.ServerCapabilities {
	// Capabilities are registered at runtime - AddTool implicitly enables the
	// tools capability, for example - so reads must be synchronized against
	// those writers.
	s.capabilitiesMu.RLock()
	defer s.capabilitiesMu.RUnlock()

	capabilities := mcp.ServerCapabilities{}

	// Only add resource capabilities if they're configured. subscribe is
	// never advertised: nothing emits notifications/resources/updated.
	if s.capabilities.resources != nil {
		capabilities.Resources = &struct {
			Subscribe   bool `json:"subscribe,omitempty"`
			ListChanged bool `json:"listChanged,omitempty"`
		}{
			ListChanged: s.capabilities.resources.listChanged,
		}
	}

	// Only add prompt capabilities if they're configured
	if s.capabilities.prompts != nil {
		capabilities.Prompts = &struct {
			ListChanged bool `json:"listChanged,omitempty"`
		}{
			ListChanged: s.capabilities.prompts.listChanged,
		}
	}

	// Only add tool capabilities if they're configured
	if s.capabilities.tools != nil {
		capabilities.Tools = &struct {
			ListChanged bool `json:"listChanged,omitempty"`
		}{
			ListChanged: s.capabilities.tools.listChanged,
		}
	}

	if s.capabilities.logging != nil && *s.capabilities.logging {
		capabilities.Logging = &struct{}{}
	}

	// Only add task capabilities if they're configured
	if s.capabilities.tasks != nil {
		tasksCapability := &mcp.TasksCapability{}

		if s.capabilities.tasks.list {
			tasksCapability.List = &struct{}{}
		}

		if s.capabilities.tasks.cancel {
			tasksCapability.Cancel = &struct{}{}
		}

		if s.capabilities.tasks.toolCallTasks {
			tasksCapability.Requests = &mcp.TaskRequestsCapability{
				Tools: &struct {
					Call *struct{} `json:"call,omitempty"`
				}{
					Call: &struct{}{},
				},
			}
		}

		capabilities.Tasks = tasksCapability
	}

	if s.capabilities.completions != nil && *s.capabilities.completions {
		capabilities.Completions = &struct{}{}
	}

	if s.capabilities.experimental != nil {
		capabilities.Experimental = s.capabilities.experimental
	}

	if s.capabilities.extensions != nil {
		capabilities.Extensions = s.capabilities.extensions
	}

	return capabilities
}

// serverImplementation returns the identity this server reports to clients.
func (s *MCPServer) serverImplementation() mcp.Implementation {
	return mcp.Implementation{
		Name:        s.name,
		Version:     s.version,
		Title:       s.implementation.Title,
		Description: s.implementation.Description,
		WebsiteURL:  s.implementation.WebsiteURL,
		Icons:       s.implementation.Icons,
	}
}

func (s *MCPServer) handleInitialize(
	ctx context.Context,
	_ any,
	request mcp.InitializeRequest,
) (*mcp.InitializeResult, *requestError) {
	capabilities := s.serverCapabilitiesSnapshot()
	// A session with no ID is a request's own: nothing the server sends later
	// reaches it, so it is promised no list_changed notification, and it
	// cannot be told from another, so it is not offered tasks/list (Tasks.md
	// row 35; see listTasks). A session with an ID, such as stdio, is
	// delivered to and keeps both.
	if session := ClientSessionFromContext(ctx); session != nil && session.SessionID() == "" {
		if capabilities.Tools != nil {
			capabilities.Tools.ListChanged = false
		}
		if capabilities.Prompts != nil {
			capabilities.Prompts.ListChanged = false
		}
		if capabilities.Resources != nil {
			capabilities.Resources.ListChanged = false
		}
		if capabilities.Tasks != nil {
			capabilities.Tasks.List = nil
		}
	}

	result := mcp.InitializeResult{
		ProtocolVersion: s.protocolVersion(request.Params.ProtocolVersion),
		ServerInfo:      s.serverImplementation(),
		Capabilities:    capabilities,
		Instructions:    s.instructions,
	}

	if session := ClientSessionFromContext(ctx); session != nil {
		session.Initialize()

		// Store client info if the session supports it
		if sessionWithClientInfo, ok := session.(SessionWithClientInfo); ok {
			sessionWithClientInfo.SetClientInfo(request.Params.ClientInfo)
			sessionWithClientInfo.SetClientCapabilities(request.Params.Capabilities)
		}
		if versioned, ok := session.(sessionProtocolVersionSetter); ok {
			versioned.SetProtocolVersion(result.ProtocolVersion)
		}
	}

	return &result, nil
}

// protocolVersion returns the protocol version to report in an
// InitializeResult, given the version the client requested.
//
// The initialize handshake was removed in protocol version 2026-07-28, so the
// negotiated version is always capped at [mcp.LATEST_LEGACY_PROTOCOL_VERSION].
// Clients reach the modern, stateless protocol via server/discover instead.
func (s *MCPServer) protocolVersion(clientVersion string) string {
	return mcp.NegotiateLegacyVersion(clientVersion)
}

func (s *MCPServer) handlePing(
	_ context.Context,
	_ any,
	_ mcp.PingRequest,
) (*mcp.EmptyResult, *requestError) {
	return &mcp.EmptyResult{}, nil
}

// handleSetLevel keeps a legacy client's logging/setLevel on its session,
// when the session keeps one (SessionWithLogging), so the level it asked for
// is the one it is served at; a session that keeps none stays at
// legacyLogLevel. The level is validated first.
func (s *MCPServer) handleSetLevel(
	ctx context.Context,
	id any,
	request mcp.SetLevelRequest,
) (*mcp.EmptyResult, *requestError) {
	switch request.Params.Level {
	case mcp.LoggingLevelDebug, mcp.LoggingLevelInfo, mcp.LoggingLevelNotice,
		mcp.LoggingLevelWarning, mcp.LoggingLevelError, mcp.LoggingLevelCritical,
		mcp.LoggingLevelAlert, mcp.LoggingLevelEmergency:
		if session, ok := ClientSessionFromContext(ctx).(SessionWithLogging); ok {
			session.SetLogLevel(request.Params.Level)
		}
		return &mcp.EmptyResult{}, nil
	}
	return nil, &requestError{
		id:   id,
		code: mcp.INVALID_PARAMS,
		err:  fmt.Errorf("invalid logging level '%s'", request.Params.Level),
	}
}

// cancelInflight handles a notifications/cancelled message per the MCP spec.
// The request is named by its exact id, read from message as the request's
// own key was.
func (s *MCPServer) cancelInflight(ctx context.Context, message json.RawMessage) {
	var cancelled struct {
		Params struct {
			RequestID json.RawMessage `json:"requestId"`
		} `json:"params"`
	}
	if json.Unmarshal(message, &cancelled) != nil || len(cancelled.Params.RequestID) == 0 {
		return
	}
	id, valid := requestIDValue(cancelled.Params.RequestID)
	if key, ok := inflightKey(ctx, id); valid && ok {
		filed, loaded := s.inflightCancels.Load(key)
		if !loaded {
			return
		}
		if s.testHookCancel != nil {
			s.testHookCancel()
		}
		// The request is cancelled, which closes what it opened, before its
		// id is free: a request that took the id any earlier could open a
		// stream on it that the cancelled one then replaces or closes. One
		// that comes meanwhile is refused as in flight. The id is freed only
		// if it is still this request's, and is left to the close the
		// request owes while it owes one: this cancel did not wait for it.
		// That is read after the cancel, not before: a request is noted as
		// owing only while it is not cancelled, so none is missed.
		request := filed.(*inflightRequest)
		request.fire()
		if _, owed := s.streamsOwed.Load(request); !owed {
			s.inflightCancels.CompareAndDelete(key, request)
		}
	}
}

// unfile frees the id request is filed under, if it still is. The entry is
// looked for by itself, not by the key its session would name now: no
// session is asked, and the id filed is the id freed. It is for the close
// of a cancelled request's stream, not for a request's return.
func (s *MCPServer) unfile(request *inflightRequest) {
	s.inflightCancels.Range(func(key, filed any) bool {
		if filed != request {
			return true
		}
		s.inflightCancels.CompareAndDelete(key, request)
		return false
	})
}

func (s *MCPServer) handleNotification(ctx context.Context, notification mcp.JSONRPCNotification) {
	s.notificationHandlersMu.RLock()
	handler, ok := s.notificationHandlers[notification.Method]
	s.notificationHandlersMu.RUnlock()

	if ok {
		handler(ctx, notification)
	}
}
