package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// shapeRuns records what ran of a call to shapeServer's tools.
type shapeRuns struct {
	mu         sync.Mutex
	handled    int
	before     int
	validation int
	errs       []error
}

func (r *shapeRuns) counts() (handled, before, validation int, errs []error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handled, r.before, r.validation, append([]error(nil), r.errs...)
}

// shapeServer serves "t", which takes an optional number a, and "r", which
// requires it, each read on demand when onDemand is set, and records what runs
// of a call: the before-call hook, the input validation handler, which refuses
// with the default text, the tool handler and the error hook.
func shapeServer(t testing.TB, validate, onDemand bool) (*MCPServer, *shapeRuns) {
	t.Helper()
	runs := &shapeRuns{}
	hooks := &Hooks{}
	hooks.AddBeforeCallTool(func(context.Context, any, *mcp.CallToolRequest) {
		runs.mu.Lock()
		runs.before++
		runs.mu.Unlock()
	})
	hooks.AddOnError(func(_ context.Context, _ any, method mcp.MCPMethod, _ any, err error) {
		if method == mcp.MethodToolsCall {
			runs.mu.Lock()
			runs.errs = append(runs.errs, err)
			runs.mu.Unlock()
		}
	})
	opts := []ServerOption{WithToolCapabilities(false), WithHooks(hooks)}
	if validate {
		opts = append(opts, WithInputValidationHandler(func(context.Context, mcp.Tool, CallArguments, InputValidationFailure) (*mcp.CallToolResult, bool) {
			runs.mu.Lock()
			runs.validation++
			runs.mu.Unlock()
			return nil, true
		}))
	}
	srv := NewMCPServer("test", "1.0.0", opts...)
	handler := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		runs.mu.Lock()
		runs.handled++
		runs.mu.Unlock()
		return mcp.NewToolResultText("ok"), nil
	}
	srv.AddTools(
		ServerTool{Tool: mcp.NewTool("t", mcp.WithNumber("a")), Handler: handler, ArgumentsOnDemand: onDemand},
		ServerTool{Tool: mcp.NewTool("r", mcp.WithNumber("a", mcp.Required())), Handler: handler, ArgumentsOnDemand: onDemand},
	)
	return srv, runs
}

// shapeCall calls tool with params, the members of its params after name, in
// the legacy era or, through HandleMessage with the headers of a Streamable
// HTTP POST, in the modern one.
func shapeCall(t testing.TB, srv *MCPServer, tool, params string, modern bool) (mcp.JSONRPCMessage, string) {
	t.Helper()
	ctx := t.Context()
	members := `{"name":"` + tool + `"` + params
	if modern {
		name, _ := mcp.EncodeHeaderValue(tool)
		hdr := http.Header{"Mcp-Protocol-Version": {"2026-07-28"}, "Mcp-Method": {"tools/call"}, "Mcp-Name": {name}}
		ctx = context.WithValue(ctx, requestHeader, hdr)
		members += `,` + readOnceMeta
	}
	answer := srv.HandleMessage(ctx, json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+members+`}}`))
	out, err := json.Marshal(answer)
	require.NoError(t, err)
	return answer, string(out)
}

// A tools/call whose arguments are sent and are neither an object nor null
// fails the CallToolRequest schema, so it is refused as invalid params with
// the fixed text at its decode, in both eras, validation on or off, read on
// demand or at once: no before-call hook, input validation handler or tool
// handler runs, and the error hook gets the reason. Mutants it catches: the
// argumentsShape call removed (the tool runs); '[' accepted (the array rows);
// the check moved after the before-call hooks (the hook runs).
func TestToolCallArgumentsNotAnObjectAreInvalidParams(t *testing.T) {
	shapes := []string{`"x"`, `"{\"a\":\"b\"}"`, `42`, `-1.5`, `[1]`, `[]`, `true`, `false`, ` [1]`}
	for _, validate := range []bool{false, true} {
		for _, onDemand := range []bool{false, true} {
			for _, modern := range []bool{false, true} {
				t.Run(fmt.Sprintf("validate=%v/ondemand=%v/modern=%v", validate, onDemand, modern), func(t *testing.T) {
					for _, params := range prefixAll(`,"arguments":`, shapes) {
						srv, runs := shapeServer(t, validate, onDemand)
						answer, out := shapeCall(t, srv, "t", params, modern)
						require.IsType(t, mcp.JSONRPCError{}, answer, "params %s: %s", params, out)
						assert.JSONEq(t, `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"invalid params for tools/call"}}`, out, "params %s", params)
						handled, before, validation, errs := runs.counts()
						assert.Zero(t, handled, "params %s: the handler ran", params)
						assert.Zero(t, before, "params %s: the before-call hook ran", params)
						assert.Zero(t, validation, "params %s: the input validation handler ran", params)
						require.Len(t, errs, 1, "params %s: the error hook", params)
						assert.ErrorIs(t, errs[0], errArgumentsNotAnObject, "params %s", params)
						_, ok := errors.AsType[*UnparsableMessageError](errs[0])
						assert.True(t, ok, "params %s: the error hook got %T", params, errs[0])
					}
				})
			}
		}
	}
}

// The decode keeps the last of duplicated arguments, as json.Unmarshal does,
// and judges that one: HandleMessage refuses the duplicate before it, but the
// decode is held to it on its own. Mutant it catches: '[' accepted.
func TestDecodeToolCallJudgesTheLastArguments(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		srv, _ := shapeServer(t, false, onDemand)
		var request mcp.CallToolRequest
		err := srv.decodeToolCall(json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":{"a":1},"arguments":[1]}}`), &request)
		assert.ErrorIs(t, err, errArgumentsNotAnObject, "on demand %v", onDemand)
		request = mcp.CallToolRequest{}
		err = srv.decodeToolCall(json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":[1],"arguments":{"a":1}}}`), &request)
		assert.NoError(t, err, "on demand %v", onDemand)
	}
}

// Arguments absent, null or an object still reach the tool: null is read as
// arguments omitted, so that validation reads it as {} and refuses a required
// property as missing. Mutant it catches: 'n' refused (the null rows).
func TestToolCallArgumentsAbsentNullOrObjectStillRun(t *testing.T) {
	params := []string{``, `,"arguments":null`, `,"arguments": null `, `,"arguments":{}`, `,"arguments":{"a":1}`}
	for _, validate := range []bool{false, true} {
		for _, onDemand := range []bool{false, true} {
			for _, modern := range []bool{false, true} {
				t.Run(fmt.Sprintf("validate=%v/ondemand=%v/modern=%v", validate, onDemand, modern), func(t *testing.T) {
					for _, p := range params {
						srv, runs := shapeServer(t, validate, onDemand)
						_, out := shapeCall(t, srv, "t", p, modern)
						text, isError, err := toolAnswer(out)
						require.NoError(t, err, "params %q", p)
						assert.Equal(t, "ok", text, "params %q", p)
						assert.False(t, isError, "params %q", p)
						handled, _, _, _ := runs.counts()
						assert.Equal(t, 1, handled, "params %q: the handler", p)
					}
					if !validate {
						return
					}
					for _, p := range params[:4] {
						srv, runs := shapeServer(t, validate, onDemand)
						_, out := shapeCall(t, srv, "r", p, modern)
						text, isError, err := toolAnswer(out)
						require.NoError(t, err, "params %q", p)
						assert.True(t, isError, "params %q", p)
						assert.Contains(t, text, "missing property 'a'", "params %q", p)
						handled, _, validation, _ := runs.counts()
						assert.Zero(t, handled, "params %q: the handler ran", p)
						assert.Equal(t, 1, validation, "params %q: the input validation handler", p)
					}
				})
			}
		}
	}
}

// A refused call leaves its id free on stdio, where the worker answers it.
// Mutant it catches: the argumentsShape call removed (the tool runs).
func TestStdioToolCallArgumentsNotAnObject(t *testing.T) {
	srv, runs := shapeServer(t, false, false)
	send, out := stdioPipes(t, srv)
	messages := stdioAnswer(t, send, out, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":[1]}}`, float64(1))
	answer := messages[len(messages)-1]
	require.Contains(t, answer, "error", "%v", answer)
	assert.Equal(t, map[string]any{"code": float64(mcp.INVALID_PARAMS), "message": "invalid params for tools/call"}, answer["error"])
	handled, _, _, _ := runs.counts()
	assert.Zero(t, handled, "the handler ran")

	messages = stdioAnswer(t, send, out, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":{}}}`, float64(1))
	answer = messages[len(messages)-1]
	require.Contains(t, answer, "result", "the id was not free: %v", answer)
	handled, _, _, _ = runs.counts()
	assert.Equal(t, 1, handled)
}

// The refusal judges the client's bytes alone: arguments a before-call hook
// sets to an array are judged by input validation, as a tool result, not
// refused as invalid params. Mutant it catches: the decoded Arguments shaped
// after the hooks instead (-32602).
func TestInputValidationRootTypeFromAHook(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		t.Run(fmt.Sprintf("ondemand=%v", onDemand), func(t *testing.T) {
			hooks := &Hooks{}
			hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { r.Params.Arguments = []any{1} })
			srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation(), WithHooks(hooks))
			ran := false
			srv.AddTools(ServerTool{Tool: mcp.NewTool("t", mcp.WithNumber("a")), ArgumentsOnDemand: onDemand,
				Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					ran = true
					return mcp.NewToolResultText("ok"), nil
				}})
			_, out := shapeCall(t, srv, "t", `,"arguments":{}`, false)
			text, isError, err := toolAnswer(out)
			require.NoError(t, err, out)
			assert.True(t, isError)
			assert.Contains(t, text, "<root>: got array, want object")
			assert.False(t, ran, "the handler ran")
		})
	}
}

func prefixAll(prefix string, values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = prefix + v
	}
	return out
}
