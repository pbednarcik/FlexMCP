package server

import (
	"context"
	"encoding/json"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// A task's check holds the tool it validates against by pointer, not a copy
// of the whole definition per task call. Mutant it catches: the tool copied
// into the check.
func TestTaskCheckHoldsItsToolByPointer(t *testing.T) {
	assert.Less(t, unsafe.Sizeof(taskCheck{}), unsafe.Sizeof(mcp.Tool{}), "taskCheck holds a copy of mcp.Tool")
}

// A task's chain validates against the tool as it was registered when the
// call came, a regular tool's and a task tool's alike: one registered again
// under the name while the task runs is not the one the input validation
// handler is shown.
func TestInputValidationInsideMiddlewareTaskKeepsTheToolItWasCalledFor(t *testing.T) {
	const again = "registered again"
	for _, taskTool := range []bool{false, true} {
		t.Run(map[bool]string{false: "regular", true: "task tool"}[taskTool], func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			seen := make(chan string, 2)
			answer := func(_ context.Context, tool mcp.Tool, _ CallArguments, _ InputValidationFailure) (*mcp.CallToolResult, bool) {
				seen <- tool.Description
				return nil, false
			}
			wait := func(r mcp.CallToolRequest) {
				close(entered)
				<-release
				if m := r.GetArguments(); m != nil {
					m["n"] = 11.0
				}
			}
			var srv *MCPServer
			var reregister func()
			if taskTool {
				srv = taskToolServer(nil, answer, func(next TaskToolHandlerFunc) TaskToolHandlerFunc {
					return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
						wait(r)
						return next(ctx, r)
					}
				}, make(chan float64, 1))
				reregister = func() {
					tool := mcp.NewToolWithRawSchema("t", again, json.RawMessage(hookSchema))
					tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportRequired}
					srv.AddTaskTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
						return &mcp.CreateTaskResult{}, nil
					})
				}
			} else {
				srv, _ = hookServer(t, hookSetup{answer: answer, opts: []ServerOption{WithInputValidationInsideMiddleware(), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
					return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						wait(r)
						return next(ctx, r)
					}
				})}})
				reregister = func() {
					tool := hookTool()
					tool.Description = again
					srv.AddTools(ServerTool{Tool: tool, Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return mcp.NewToolResultText("again"), nil
					}})
				}
			}
			answered := make(chan string, 1)
			go func() {
				out, err := callForAnswer(t.Context(), srv, `{"n":1}`, true)
				if err != nil {
					out = err.Error()
				}
				answered <- out
			}()
			<-entered
			reregister()
			close(release)
			out := <-answered
			require.Len(t, seen, 1, "the chain's validation was not asked: %s", out)
			assert.NotEqual(t, again, <-seen, "the handler was shown the tool registered while the task ran")
		})
	}
}
