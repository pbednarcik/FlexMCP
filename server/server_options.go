package server

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// WithCacheHints sets the default SEP-2549 caching hints advertised on
// tools/list, prompts/list, resources/list, resources/templates/list,
// resources/read, and server/discover results.
//
// ttlMs is a freshness hint in milliseconds: clients may reuse a cached
// response for that long before re-fetching. Zero, the default, asks clients
// to revalidate every time. scope controls whether shared intermediaries may
// cache the response across authorization contexts.
//
// The hints are only emitted to clients using protocol version 2026-07-28 or
// later, which is where the fields were introduced. A negative ttlMs is not
// a value the protocol allows and is advertised as 0.
func WithCacheHints(ttlMs int64, scope mcp.CacheScope) ServerOption {
	return func(s *MCPServer) {
		s.capabilitiesMu.Lock()
		defer s.capabilitiesMu.Unlock()
		if s.cacheHints == nil {
			s.cacheHints = make(map[mcp.MCPMethod]cacheHints)
		}
		s.cacheHints[""] = cacheHints{ttlMs: max(ttlMs, 0), scope: scope}
	}
}

// WithMethodCacheHints sets the SEP-2549 caching hints advertised on the
// result of a single method, overriding any default set by [WithCacheHints].
// A negative ttlMs is advertised as 0.
func WithMethodCacheHints(method mcp.MCPMethod, ttlMs int64, scope mcp.CacheScope) ServerOption {
	return func(s *MCPServer) {
		s.capabilitiesMu.Lock()
		defer s.capabilitiesMu.Unlock()
		if s.cacheHints == nil {
			s.cacheHints = make(map[mcp.MCPMethod]cacheHints)
		}
		s.cacheHints[method] = cacheHints{ttlMs: max(ttlMs, 0), scope: scope}
	}
}

// WithPaginationLimit sets the maximum page size for list results.
// Zero and negative limits leave the list unpaged.
func WithPaginationLimit(limit int) ServerOption {
	return func(s *MCPServer) {
		s.paginationLimit = &limit
	}
}

// WithToolResultSizeLimit replaces a tool result whose JSON encoding is
// larger than maxBytes with an error result. The oversized payload is not
// sent. The same check runs for a synchronous call and for both task
// execution paths, before the result is stored. A validation refusal over
// the limit is answered with the size-limit error instead. Zero and negative
// limits disable the check.
func WithToolResultSizeLimit(maxBytes int) ServerOption {
	return func(s *MCPServer) {
		s.toolResultSizeLimit = maxBytes
	}
}

// WithResourceCapabilities configures resource-related server capabilities:
// listChanged announces resource list changes to clients that listen for
// them. subscribe is accepted and ignored: this server emits no
// notifications/resources/updated yet, so it advertises no per-resource
// subscriptions and grants none on subscriptions/listen, whatever is asked.
func WithResourceCapabilities(_ bool, listChanged bool) ServerOption {
	return func(s *MCPServer) {
		// Always create a non-nil capability object
		s.capabilities.resources = &resourceCapabilities{
			listChanged: listChanged,
		}
		s.markServed(servesResources)
	}
}

// WithPromptCompletionProvider sets a custom prompt completion provider
func WithPromptCompletionProvider(provider PromptCompletionProvider) ServerOption {
	return func(s *MCPServer) {
		s.promptCompletionProvider = provider
	}
}

// WithResourceCompletionProvider sets a custom resource completion provider
func WithResourceCompletionProvider(provider ResourceCompletionProvider) ServerOption {
	return func(s *MCPServer) {
		s.resourceCompletionProvider = provider
	}
}

// WithToolHandlerMiddleware allows adding a middleware for the
// tool handler call chain.
func WithToolHandlerMiddleware(
	toolHandlerMiddleware ToolHandlerMiddleware,
) ServerOption {
	return func(s *MCPServer) {
		s.userToolMiddlewares.Add(1)
		s.appendToolMiddleware(toolHandlerMiddleware)
	}
}

// appendToolMiddleware adds mw to the tool handler call chain.
func (s *MCPServer) appendToolMiddleware(mw ToolHandlerMiddleware) {
	s.toolMiddlewareMu.Lock()
	s.toolHandlerMiddlewares = append(s.toolHandlerMiddlewares, mw)
	s.toolMiddlewareMu.Unlock()
}

// Use adds one or more tool handler middlewares to the server.
// Middleware is applied in the order added (outermost first), matching net/http convention.
// A task tool registered with AddTaskTools is not wrapped by these: it has
// a chain of its own, see UseForTaskTools.
func (s *MCPServer) Use(mw ...ToolHandlerMiddleware) {
	s.userToolMiddlewares.Add(int32(len(mw)))
	s.toolMiddlewareMu.Lock()
	s.toolHandlerMiddlewares = append(s.toolHandlerMiddlewares, mw...)
	s.toolMiddlewareMu.Unlock()
}

// WithTaskToolHandlerMiddleware adds a middleware to the task tool handler
// call chain; see UseForTaskTools.
func WithTaskToolHandlerMiddleware(mw TaskToolHandlerMiddleware) ServerOption {
	return func(s *MCPServer) {
		s.UseForTaskTools(mw)
	}
}

// UseForTaskTools adds one or more task tool handler middlewares to the
// server, applied in the order added, outermost first, around the handler of
// every task tool registered with AddTaskTools. A middleware that returns an
// error fails the task with it. The tool middlewares (Use) do not wrap task
// tools: their chain carries a CallToolResult, a task tool's handler returns
// task creation info.
func (s *MCPServer) UseForTaskTools(mw ...TaskToolHandlerMiddleware) {
	s.userToolMiddlewares.Add(int32(len(mw)))
	s.toolMiddlewareMu.Lock()
	s.taskToolHandlerMiddlewares = append(s.taskToolHandlerMiddlewares, mw...)
	s.toolMiddlewareMu.Unlock()
}

// WithResourceHandlerMiddleware allows adding a middleware for the
// resource handler call chain.
func WithResourceHandlerMiddleware(
	resourceHandlerMiddleware ResourceHandlerMiddleware,
) ServerOption {
	return func(s *MCPServer) {
		s.resourceMiddlewareMu.Lock()
		s.resourceHandlerMiddlewares = append(s.resourceHandlerMiddlewares, resourceHandlerMiddleware)
		s.resourceMiddlewareMu.Unlock()
	}
}

// WithResourceRecovery adds a middleware that recovers from panics in resource handlers.
func WithResourceRecovery() ServerOption {
	return WithResourceHandlerMiddleware(func(next ResourceHandlerFunc) ResourceHandlerFunc {
		return func(ctx context.Context, request mcp.ReadResourceRequest) (result []mcp.ResourceContents, err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf(
						"panic recovered in %s resource handler: %v",
						request.Params.URI,
						r,
					)
				}
			}()
			return next(ctx, request)
		}
	})
}

// WithToolFilter adds a filter function that controls tool visibility and access.
// The filter is applied both when listing tools (tools/list) and when calling
// tools (tools/call). A tool that is filtered out cannot be discovered or
// invoked, ensuring that filters act as an access control boundary rather than
// just a visibility hint. Call-time checks pass only the requested tool to the
// filter, while list-time checks pass the full candidate list.
func WithToolFilter(
	toolFilter ToolFilterFunc,
) ServerOption {
	return func(s *MCPServer) {
		s.toolFiltersMu.Lock()
		s.toolFilters = append(s.toolFilters, toolFilter)
		s.toolFiltersMu.Unlock()
	}
}

// WithPromptHandlerMiddleware allows adding a middleware for the
// prompt handler call chain.
func WithPromptHandlerMiddleware(
	promptHandlerMiddleware PromptHandlerMiddleware,
) ServerOption {
	return func(s *MCPServer) {
		s.promptMiddlewareMu.Lock()
		s.promptHandlerMiddlewares = append(s.promptHandlerMiddlewares, promptHandlerMiddleware)
		s.promptMiddlewareMu.Unlock()
	}
}

// WithPromptFilter adds a filter function that controls prompt visibility and
// access. The filter is applied both when listing prompts (prompts/list) and
// when retrieving a prompt (prompts/get). A prompt that is filtered out cannot
// be discovered or accessed. Get-time checks pass only the requested prompt to
// the filter, while list-time checks pass the full candidate list.
func WithPromptFilter(
	promptFilter PromptFilterFunc,
) ServerOption {
	return func(s *MCPServer) {
		s.promptFiltersMu.Lock()
		s.promptFilters = append(s.promptFilters, promptFilter)
		s.promptFiltersMu.Unlock()
	}
}

// WithRecovery adds a middleware that recovers from panics in tool handlers.
func WithRecovery() ServerOption {
	return func(s *MCPServer) {
		s.appendToolMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
			return func(ctx context.Context, request mcp.CallToolRequest) (result *mcp.CallToolResult, err error) {
				defer func() {
					if r := recover(); r != nil {
						err = fmt.Errorf(
							"panic recovered in %s tool handler: %v",
							request.Params.Name,
							r,
						)
					}
				}()
				return next(ctx, request)
			}
		})
	}
}

// WithInputSchemaValidation enables server-side validation of tool call
// arguments against each tool's declared inputSchema. When validation fails
// the server returns a tool execution error result (CallToolResult with
// IsError: true) per [SEP-1303] so that the language model receives the
// failure details in its context window and can self-correct (for example,
// when it sends an unknown parameter name).
//
// Validation is opt-in to preserve backwards compatibility with servers whose
// hand-written schemas may not perfectly describe the arguments their handlers
// actually accept. Enabling it is recommended for new servers and for any
// server whose schemas are accurate.
//
// A tool whose input schema cannot be compiled (malformed JSON, an
// unsupported dialect, a $ref the compiler will not fetch) is refused at
// registration, which panics as it does for an invalid x-mcp-header
// annotation: the schema is compiled once there and kept, so no call pays
// for it, and no tool is served unvalidated by mistake.
//
// A call past the bounds on its arguments is refused before the schema is
// checked; WithMaxValidatedValues sets one of them.
//
// A number is judged as written, exactly, and as well as the float64 nearest
// it, which a float64 field binds and GetFloat reads, when that is another
// value: 1e-400 is then 0, and fails an exclusiveMinimum of 0, and
// 9007199254740993, typed as number or not typed at all, is 2^53 and fails a
// minimum, const or enum of itself. A number is judged as written alone only
// when one schema it must pass restricts it to integer, by its own type or
// through $ref or allOf, or every branch of an alternative that can hold a
// number does: each of anyOf, each of oneOf, or then and else, leaving out a
// branch whose type lists neither number nor integer, as {"type":"null"}
// beside {"type":"integer"}; a branch with no type stays in. Before draft
// 2019-09 a schema with $ref is its $ref alone, as the validator reads it.
// One integer branch among others that can hold a number does not count, nor
// do if, then without else, contains, dependentSchemas, an unevaluated
// keyword, the target of $dynamicRef or $recursiveRef and all below it, or a
// step around a loop of schemas on one value, even one behind a branch of an
// alternative with another way out, which is stricter than the validator.
// A member or an item below an alternative counts every branch its object or
// array can pass, leaving out at a member a branch whose type excludes object
// and at an item one whose type excludes array, so an integer member stays
// exact below Pydantic's Optional[Model] (an anyOf of the model and null),
// Union[str, Model] or a nullable object. A branch with no type, such as
// {"const": null}, an enum of scalars or a not, still counts, so an integer
// member below an anyOf of the model and {"const": null} is judged both
// ways: type the branch, {"type": "null"}, to keep it exact. A member that not every object
// branch types integer, as a field one variant of a discriminated union
// names, is judged both ways, so an integer past 2^53 there must meet the
// schema as its float64 too.
// What the schema alone decides is worked out once per registered schema, as
// calls first need it, within a bound that grows with the schema's size, and
// what a call's keys choose by the call itself, bounded by the number of
// values and an allowance of the same size; past the first bound every
// number under that schema is judged both ways, past the second every number
// of the call. Whether a call runs or is refused depends on the call and the
// schema alone, not on the calls before it; a refusal lists its failures in
// no set order.
// Such a number stays exact for an integer field; read into a float64 field
// or by GetFloat it is the float64 nearest it, which past 2^53 can lie past a
// bound the literal met.
//
// [SEP-1303]: https://modelcontextprotocol.io/seps/1303-input-validation-errors-as-tool-execution-errors
func WithInputSchemaValidation() ServerOption {
	return func(s *MCPServer) {
		if s.inputValidator == nil {
			s.inputValidator = newInputSchemaValidator()
		}
	}
}

// DefaultMaxValidatedValues is the cap on a call's values when
// WithMaxValidatedValues is not given.
const DefaultMaxValidatedValues = 100_000

// WithMaxValidatedValues refuses, before the schema is checked, a call whose
// arguments hold more than n values, as a tool execution error whose violation
// has the Keyword "tooManyValues" and the Expected.Limit n. A value is an item
// of an array or a member of an object, an empty one counts as one, and a
// string is one value at any length. The default is
// DefaultMaxValidatedValues; zero or less removes the cap. The option does
// nothing without input validation, and its order among the options doesn't
// matter.
func WithMaxValidatedValues(n int) ServerOption {
	return func(s *MCPServer) {
		s.maxValidatedValues = n
	}
}

// WithStrictInputSchemaDefault sets additionalProperties:false on every
// registered tool's input schema when the tool author has not configured the
// field explicitly. Tools published by such a server reject unknown property
// names — at the client (which sees the strict schema in tools/list) and at
// the server when [WithInputSchemaValidation] is also enabled.
//
// Tools that supply [mcp.Tool.RawInputSchema] are not modified: those authors
// have opted out of the structured-schema helpers and own additionalProperties
// themselves. Tools that explicitly call
// [mcp.WithSchemaAdditionalProperties] are left untouched, so a single tool
// can opt back into permissive behaviour while the server default stays
// strict.
//
// The option is independent of [WithInputSchemaValidation]: setting strict
// schemas without server-side enforcement still steers schema-aware clients
// and language models away from unknown arguments.
func WithStrictInputSchemaDefault() ServerOption {
	return func(s *MCPServer) {
		s.strictInputSchemaDefault = true
	}
}

// WithOutputSchemaValidation enables server-side validation of tool call
// results against each tool's declared outputSchema. When a tool returns a
// CallToolResult whose StructuredContent does not conform to the schema, the
// server replaces the result with a tool execution error (CallToolResult with
// IsError: true) so the client never sees a result that violates the
// declared contract.
//
// The MCP tools specification states that when an outputSchema is provided,
// the tool result MUST include structuredContent conforming to that schema.
// Enabling this option enforces that contract at runtime.
//
// Validation is skipped for results whose StructuredContent is nil and for
// error results (IsError: true). A tool whose output schema cannot be
// compiled is refused at registration, as WithInputSchemaValidation refuses
// an input schema.
//
// This option is opt-in to preserve backwards compatibility with servers
// whose hand-written output schemas may not perfectly describe the values
// their handlers actually return. Enabling it is recommended for any server
// whose schemas are accurate.
func WithOutputSchemaValidation() ServerOption {
	return func(s *MCPServer) {
		if s.outputValidator == nil {
			s.outputValidator = newOutputSchemaValidator()
		}
	}
}

// WithHooks allows adding hooks that will be called before or after
// either [all] requests or before / after specific request methods, or else
// prior to returning an error to the client.
func WithHooks(hooks *Hooks) ServerOption {
	return func(s *MCPServer) {
		s.hooks = hooks
	}
}

// GetHooks returns the server's current Hooks instance, or nil if no hooks
// have been configured. The returned pointer can be used to add additional
// hooks via the Add* methods without replacing existing hook registrations.
func (s *MCPServer) GetHooks() *Hooks {
	return s.hooks
}

// WithTaskHooks allows adding hooks for task lifecycle events.
// Use these hooks to monitor task execution, track metrics, and observe
// task-augmented tool behavior.
func WithTaskHooks(taskHooks *TaskHooks) ServerOption {
	return func(s *MCPServer) {
		s.taskHooks = taskHooks
	}
}

// WithMaxConcurrentTasks sets a limit on the maximum number of concurrent running tasks.
// When this limit is reached, attempts to create new tasks will fail with an error.
// If not set, the limit is 100, as [MemoryTasks] runs by default; set to 0
// or less, there is no limit on concurrent tasks. A task counts until its
// handler returns, not until it is cancelled or expires, as with
// [WithMemoryTasksMaxRunning].
func WithMaxConcurrentTasks(limit int) ServerOption {
	return func(s *MCPServer) {
		s.maxConcurrentTasks = &limit
	}
}

// WithTaskTTL bounds how long a task is kept after its creation: a request
// asking for a longer TTL, or none, gets this one, and the task reports the
// TTL it got. A task's result is held in memory until its TTL passes, and a
// client that polls rather than listens may never fetch it, so a server
// open to many clients wants a bound. Without the option a task gets the
// TTL its request asks, and none when it asks nothing; zero or less says
// the same. That includes a task that ended at once, its arguments failing
// validation or a hook of its creation panicking.
//
// A TTL is the most a task is kept, not a promise to keep it. Whatever the
// TTL, a server keeps at most 1,000 ended tasks, as [MemoryTasks] does by
// default, for all its clients together: a task is kept until its TTL
// passes or until 1,000 tasks that ended after it push it out, whichever
// comes first, and a poll for it then answers that it is not found. A task
// still working is never pushed out, and a tasks/result waiting on it gets
// its result once it ends, though the task is pushed out then; one whose TTL
// passes first has expired.
func WithTaskTTL(d time.Duration) ServerOption {
	return func(s *MCPServer) {
		s.taskTTL = d
	}
}

// WithTaskKey sets the secret that authenticates the Tasks extension's task
// ids: a strong random secret of at least 32 bytes, or the option panics.
// Servers sharing the key and the namespace open each other's ids.
//
// Without the option, the server makes a random key when it is built, so
// rebuilding it, or building a second one, turns its live ids "gone".
func WithTaskKey(key []byte) ServerOption {
	if len(key) < taskKeyMinLen {
		panic(fmt.Sprintf("server.WithTaskKey: the key has %d bytes and needs at least %d", len(key), taskKeyMinLen))
	}
	key = append([]byte(nil), key...)
	return func(s *MCPServer) {
		s.taskKey = key
	}
}

// WithTaskCaller binds each Tasks extension task id to the identity caller
// returns for the request's context, typically the authenticated principal;
// any other caller is told no such task exists.
//
// Without it, ids are bound to no one: in an authenticated deployment anyone
// holding an id can read the task, cancel it and answer its input requests.
// Ids travel in the Mcp-Name header, so proxies and access logs see them.
// Never bind a connection or session key, which changes on reconnect, or
// clientInfo, which the client sets itself.
//
// caller sees the request's context as the transport built it, with what
// [WithHTTPContextFunc] and the like put there, before any tool middleware:
// a principal that tool middleware sets is not seen. It runs in each tasks/*
// request, and twice for a call that hands over: when [NewTaskResult] seals
// the id and when the answer is checked. It must be cheap, and stable for a
// request, or the check refuses the hand-over.
func WithTaskCaller(caller func(ctx context.Context) string) ServerOption {
	return func(s *MCPServer) {
		s.taskCaller = caller
	}
}

// WithTaskNamespace sets the namespace the Tasks extension's task ids are
// authenticated under; "" keeps the default, the server's name.
func WithTaskNamespace(namespace string) ServerOption {
	return func(s *MCPServer) {
		s.taskNamespace = namespace
	}
}

// WithPromptCapabilities configures prompt-related server capabilities
func WithPromptCapabilities(listChanged bool) ServerOption {
	return func(s *MCPServer) {
		// Always create a non-nil capability object
		s.capabilities.prompts = &promptCapabilities{
			listChanged: listChanged,
		}
		s.markServed(servesPrompts)
	}
}

// WithToolCapabilities configures tool-related server capabilities
func WithToolCapabilities(listChanged bool) ServerOption {
	return func(s *MCPServer) {
		// Always create a non-nil capability object
		s.capabilities.tools = &toolCapabilities{
			listChanged: listChanged,
		}
		s.markServed(servesTools)
	}
}

// WithLogging enables logging capabilities for the server
func WithLogging() ServerOption {
	return func(s *MCPServer) {
		s.capabilities.logging = new(true)
		s.markServed(servesLogging)
	}
}

// WithTaskCapabilities configures task-related server capabilities: the
// 2025-11-25 tasks capability, advertised in the answer to initialize.
// server/discover leaves it out, because protocol version 2026-07-28 moved
// tasks into the Tasks extension (see mcp.ExtensionTasks).
func WithTaskCapabilities(list, cancel, toolCallTasks bool) ServerOption {
	return func(s *MCPServer) {
		// Always create a non-nil capability object
		s.capabilities.tasks = &taskCapabilities{
			list:          list,
			cancel:        cancel,
			toolCallTasks: toolCallTasks,
		}
		s.markServed(servesTasks)
		s.setServed(servesTasksList, list)
		s.setServed(servesTasksCancel, cancel)
	}
}

// WithInstructions sets the server instructions for the client returned in the initialize response
func WithInstructions(instructions string) ServerOption {
	return func(s *MCPServer) {
		s.instructions = instructions
	}
}

// WithCompletions enables the completion capability
func WithCompletions() ServerOption {
	return func(s *MCPServer) {
		s.capabilities.completions = new(true)
		s.markServed(servesCompletions)
	}
}

// WithExperimental sets experimental, non-standard capabilities on the server.
func WithExperimental(experimental map[string]any) ServerOption {
	return func(s *MCPServer) {
		s.capabilities.experimental = experimental
	}
}

// WithExtensions advertises support for optional MCP extensions beyond the
// core protocol, as a map of extension identifier to that extension's settings
// object. An empty object means the extension is supported with no additional
// settings.
//
// Extension identifiers follow the _meta key naming rules, so they carry a
// mandatory prefix - for example "io.modelcontextprotocol/ui" for MCP Apps.
// The Tasks extension is not advertised this way: [WithTaskHandler] does it.
// A Tasks entry given here is replaced by the advertised one when a handler
// is set, and panics at construction without one.
//
// The map is copied, so later changes to it do not reach the server.
//
// Extensions were formalized in protocol version 2026-07-28. When one party
// supports an extension and the other does not, the supporting party must
// either fall back to core protocol behaviour or reject the request.
func WithExtensions(extensions map[string]any) ServerOption {
	return func(s *MCPServer) {
		s.capabilities.extensions = maps.Clone(extensions)
	}
}

// WithIcons sets the server icons for the implementation metadata returned
// during initialization. The icons slice and nested Sizes fields are defensively
// copied to prevent external mutation.
func WithIcons(icons ...mcp.Icon) ServerOption {
	return func(s *MCPServer) {
		copied := make([]mcp.Icon, len(icons))
		for i, icon := range icons {
			copied[i] = icon
			if icon.Sizes != nil {
				copied[i].Sizes = make([]string, len(icon.Sizes))
				copy(copied[i].Sizes, icon.Sizes)
			}
		}
		s.implementation.Icons = copied
	}
}

// WithTitle sets the human-readable display title for the server implementation.
func WithTitle(title string) ServerOption {
	return func(s *MCPServer) {
		s.implementation.Title = title
	}
}

// WithDescription sets the description for the server implementation.
func WithDescription(description string) ServerOption {
	return func(s *MCPServer) {
		s.implementation.Description = description
	}
}

// WithWebsiteURL sets the website URL for the server implementation.
func WithWebsiteURL(websiteURL string) ServerOption {
	return func(s *MCPServer) {
		s.implementation.WebsiteURL = websiteURL
	}
}
