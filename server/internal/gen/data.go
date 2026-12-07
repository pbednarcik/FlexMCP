package main

type MCPRequestType struct {
	MethodName  string
	ParamType   string
	ResultType  string
	HookName    string
	Group       string
	GroupName   string
	HandlerFunc string
	ResultIsAny bool // If true, result type is 'any' instead of '*mcp.ResultType'
	// Decode, when set, is the server method that decodes the request in
	// place of json.Unmarshal(message, &request).
	Decode string
	// Before, when set, is the server method that runs the hooks before the
	// request, instead of the hooks' own.
	Before string
	// Settle, when set, is the server method run on the request once the
	// handler returns, before the hooks after the request see it.
	Settle string
	// Final, when set, is the server method run on the result last, after
	// the hooks after the request, which may answer an error instead. Its
	// signature is (ctx context.Context, id any, result any) *requestError.
	Final string
	// HeaderCheck, when set, hands HandlerFunc the Mcp-Param-* check
	// handleMessageRead made of the request, as its last argument.
	HeaderCheck bool
	// RemovedInModern marks methods removed by protocol version 2026-07-28.
	// They are rejected with METHOD_NOT_FOUND on requests declaring that
	// version or later.
	RemovedInModern bool
	// RequiresModern marks methods introduced by protocol version 2026-07-28.
	// They are rejected with METHOD_NOT_FOUND on legacy requests.
	RequiresModern bool
	// ModernHandler, when set, is the server method that serves modern
	// requests, with ModernParamType and ModernResultType. Those fire only the
	// untyped hooks, OnBeforeAny, OnSuccess and OnError; legacy requests keep
	// HandlerFunc and the typed hooks. ModernGate is the server method that
	// reports whether modern requests are served at all; when it does not,
	// they get METHOD_NOT_FOUND. An entry without a HandlerFunc has no legacy
	// branch: a legacy request gets METHOD_NOT_FOUND. An entry without a
	// HookName has no typed hooks.
	ModernHandler    string
	ModernParamType  string
	ModernResultType string
	ModernGate       string
}

var MCPRequestTypes = []MCPRequestType{
	{
		MethodName:      "MethodInitialize",
		ParamType:       "InitializeRequest",
		ResultType:      "InitializeResult",
		HookName:        "Initialize",
		HandlerFunc:     "handleInitialize",
		RemovedInModern: true,
	}, {
		MethodName:      "MethodPing",
		ParamType:       "PingRequest",
		ResultType:      "EmptyResult",
		HookName:        "Ping",
		HandlerFunc:     "handlePing",
		RemovedInModern: true,
	}, {
		MethodName:     "MethodServerDiscover",
		ParamType:      "DiscoverRequest",
		ResultType:     "DiscoverResult",
		HookName:       "Discover",
		HandlerFunc:    "handleDiscover",
		RequiresModern: true,
	}, {
		MethodName:     "MethodSubscriptionsListen",
		ParamType:      "SubscriptionsListenRequest",
		ResultType:     "SubscriptionsListenResult",
		HookName:       "SubscriptionsListen",
		HandlerFunc:    "handleSubscriptionsListen",
		RequiresModern: true,
	}, {
		MethodName:      "MethodSetLogLevel",
		ParamType:       "SetLevelRequest",
		ResultType:      "EmptyResult",
		Group:           "logging",
		GroupName:       "Logging",
		HookName:        "SetLevel",
		HandlerFunc:     "handleSetLevel",
		RemovedInModern: true,
	}, {
		MethodName:  "MethodResourcesList",
		ParamType:   "ListResourcesRequest",
		ResultType:  "ListResourcesResult",
		Group:       "resources",
		GroupName:   "Resources",
		HookName:    "ListResources",
		HandlerFunc: "handleListResources",
	}, {
		MethodName:  "MethodResourcesTemplatesList",
		ParamType:   "ListResourceTemplatesRequest",
		ResultType:  "ListResourceTemplatesResult",
		Group:       "resources",
		GroupName:   "Resources",
		HookName:    "ListResourceTemplates",
		HandlerFunc: "handleListResourceTemplates",
	}, {
		MethodName:  "MethodResourcesRead",
		ParamType:   "ReadResourceRequest",
		ResultType:  "ReadResourceResult",
		Group:       "resources",
		GroupName:   "Resources",
		HookName:    "ReadResource",
		HandlerFunc: "handleReadResource",
	}, {
		MethodName:  "MethodPromptsList",
		ParamType:   "ListPromptsRequest",
		ResultType:  "ListPromptsResult",
		Group:       "prompts",
		GroupName:   "Prompts",
		HookName:    "ListPrompts",
		HandlerFunc: "handleListPrompts",
	}, {
		MethodName:  "MethodPromptsGet",
		ParamType:   "GetPromptRequest",
		ResultType:  "GetPromptResult",
		Group:       "prompts",
		GroupName:   "Prompts",
		HookName:    "GetPrompt",
		HandlerFunc: "handleGetPrompt",
	}, {
		MethodName:  "MethodToolsList",
		ParamType:   "ListToolsRequest",
		ResultType:  "ListToolsResult",
		Group:       "tools",
		GroupName:   "Tools",
		HookName:    "ListTools",
		HandlerFunc: "handleListTools",
	}, {
		MethodName:  "MethodToolsCall",
		ParamType:   "CallToolRequest",
		ResultType:  "CallToolResult",
		Group:       "tools",
		GroupName:   "Tools",
		HookName:    "CallTool",
		HandlerFunc: "handleToolCallChecked",
		HeaderCheck: true,
		ResultIsAny: true, // Returns 'any' to support both CallToolResult and CreateTaskResult
		Decode:      "decodeToolCall",
		Before:      "beforeToolCall",
		Settle:      "settleToolCall",
		Final:       "guardToolCallResult",
	}, {
		MethodName:  "MethodTasksGet",
		ParamType:   "GetTaskRequest",
		ResultType:  "GetTaskResult",
		Group:       "tasks",
		GroupName:   "Tasks",
		HookName:    "GetTask",
		HandlerFunc: "handleGetTask",
		Final:       "guardTaskMethodResult",

		ModernHandler:    "handleExtensionGetTask",
		ModernParamType:  "ExtensionTaskRequest",
		ModernResultType: "ExtensionTaskStateResult",
		ModernGate:       "servesTaskExtension",
	}, {
		MethodName:      "MethodTasksList",
		ParamType:       "ListTasksRequest",
		ResultType:      "ListTasksResult",
		Group:           "tasksList",
		GroupName:       "tasks.list",
		HookName:        "ListTasks",
		HandlerFunc:     "handleListTasks",
		RemovedInModern: true,
	}, {
		MethodName:      "MethodTasksResult",
		ParamType:       "TaskResultRequest",
		ResultType:      "TaskResultResult",
		Group:           "tasks",
		GroupName:       "Tasks",
		HookName:        "TaskResult",
		HandlerFunc:     "handleTaskResult",
		RemovedInModern: true,
	}, {
		MethodName:  "MethodTasksCancel",
		ParamType:   "CancelTaskRequest",
		ResultType:  "CancelTaskResult",
		Group:       "tasksCancel",
		GroupName:   "tasks.cancel",
		HookName:    "CancelTask",
		HandlerFunc: "handleCancelTask",
		Final:       "guardTaskMethodResult",

		ModernHandler:    "handleExtensionCancelTask",
		ModernParamType:  "ExtensionTaskRequest",
		ModernResultType: "Result",
		ModernGate:       "servesTaskExtension",
	}, {
		MethodName:       "MethodTasksUpdate",
		RequiresModern:   true,
		Final:            "guardTaskMethodResult",
		ModernHandler:    "handleExtensionUpdateTask",
		ModernParamType:  "UpdateExtensionTaskRequest",
		ModernResultType: "Result",
		ModernGate:       "servesTaskExtension",
	}, {
		MethodName:  "MethodCompletionComplete",
		ParamType:   "CompleteRequest",
		ResultType:  "CompleteResult",
		Group:       "completions",
		GroupName:   "Completions",
		HookName:    "Complete",
		HandlerFunc: "handleComplete",
	},
}
