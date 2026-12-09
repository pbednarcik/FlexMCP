package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// chainKey is the key under which recordingMiddleware hands its value down.
type chainKey struct{}

// chainRuns records what recordingMiddleware saw of the calls it wrapped.
type chainRuns struct {
	mu sync.Mutex
	// sent are the arguments of each call as the middleware was handed it.
	sent    []map[string]any
	results []*mcp.CallToolResult
	errs    []error
}

func (r *chainRuns) record(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f()
}

// recordingMiddleware is a tool handler middleware that records each call it
// is handed and what the rest of the chain answered it, and hands the chain
// "middleware" under chainKey in the context.
func recordingMiddleware(runs *chainRuns) ServerOption {
	return WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
		return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			runs.record(func() { runs.sent = append(runs.sent, r.GetArguments()) })
			result, err := next(context.WithValue(ctx, chainKey{}, "middleware"), r)
			runs.record(func() {
				runs.results = append(runs.results, result)
				runs.errs = append(runs.errs, err)
			})
			return result, err
		}
	})
}

// rewritingMiddleware is a tool handler middleware that hands the chain the
// call with its Arguments replaced by arguments.
func rewritingMiddleware(arguments map[string]any) ServerOption {
	return WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
		return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			r.Params.Arguments = arguments
			return next(ctx, r)
		}
	})
}

// With validation inside the middleware, a middleware sees a refused call as
// it sees any other: it is handed the call, and the refusal, the default one
// or the input validation handler's, is what the chain answers it.
func TestInputValidationInsideMiddlewareMiddlewareSeesRefusal(t *testing.T) {
	for name, answer := range map[string]InputValidationHandler{
		"default refusal": nil,
		"hook's refusal":  refuseWith(mcp.NewToolResultText("mine")),
	} {
		t.Run(name, func(t *testing.T) {
			chain := &chainRuns{}
			srv, runs := hookServer(t, hookSetup{answer: answer, opts: []ServerOption{WithInputValidationInsideMiddleware(), recordingMiddleware(chain)}})
			text, isError := hookAnswer(t, hookCall(t, srv, `{"n":11}`, false))
			assert.True(t, isError, "the refusal arrived without isError")
			if answer == nil {
				assert.True(t, strings.HasPrefix(text, "input schema validation failed: "), text)
			} else {
				assert.Equal(t, "mine", text)
			}
			_, handlers := runs.counts()
			assert.Zero(t, handlers, "the handler ran on a refusal")

			chain.mu.Lock()
			defer chain.mu.Unlock()
			require.Len(t, chain.results, 1, "the middleware did not see the refused call")
			assert.Equal(t, map[string]any{"n": float64(11)}, chain.sent[0])
			assert.NoError(t, chain.errs[0])
			require.NotNil(t, chain.results[0])
			assert.True(t, chain.results[0].IsError)
			require.NotEmpty(t, chain.results[0].Content)
			assert.Equal(t, text, chain.results[0].Content[0].(mcp.TextContent).Text)
		})
	}
}

// The input validation handler gets the context the chain hands the tool
// handler: a value a middleware put in it is there.
func TestInputValidationInsideMiddlewareHookSeesChainContext(t *testing.T) {
	var mu sync.Mutex
	var hookCtx, handlerCtx context.Context
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false),
		WithInputValidationInsideMiddleware(),
		WithInputValidationHandler(func(ctx context.Context, _ mcp.Tool, _ CallArguments, _ InputValidationFailure) (*mcp.CallToolResult, bool) {
			mu.Lock()
			defer mu.Unlock()
			hookCtx = ctx
			return nil, false
		}),
		recordingMiddleware(&chainRuns{}),
	)
	srv.AddTool(mcp.NewToolWithRawSchema("t", "", json.RawMessage(hookSchema)), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		mu.Lock()
		defer mu.Unlock()
		handlerCtx = ctx
		return mcp.NewToolResultText("ran"), nil
	})
	text, isError := hookAnswer(t, hookCall(t, srv, `{"n":11}`, false))
	assert.Equal(t, "ran", text)
	assert.False(t, isError)

	mu.Lock()
	defer mu.Unlock()
	require.NotNil(t, hookCtx, "the hook was not called")
	assert.Equal(t, "middleware", hookCtx.Value(chainKey{}), "the middleware's value is missing from the hook's context")
	assert.True(t, hookCtx == handlerCtx, "the hook's context is not the one the handler got")
}

// Validation reads the call the chain hands it: a middleware that replaces
// the arguments has its own validated, not the client's, whichever way the
// client's numbers were written and however the tool reads its arguments.
func TestInputValidationInsideMiddlewareValidatesTheRewrite(t *testing.T) {
	for _, leg := range []struct {
		name     string
		sent     string
		rewrite  map[string]any
		onDemand bool
		refused  bool
	}{
		{name: "to invalid", sent: `{"n":1}`, rewrite: map[string]any{"n": 11}, refused: true},
		{name: "to invalid, an exponent sent", sent: `{"n":1e0}`, rewrite: map[string]any{"n": 11}, refused: true},
		{name: "to invalid, on demand", sent: `{"n":1}`, rewrite: map[string]any{"n": 11}, onDemand: true, refused: true},
		{name: "to valid", sent: `{"n":11}`, rewrite: map[string]any{"n": 1}},
		{name: "to valid, an exponent sent", sent: `{"n":11e0}`, rewrite: map[string]any{"n": 1}},
	} {
		t.Run(leg.name, func(t *testing.T) {
			srv, runs := hookServer(t, hookSetup{
				answer:   refuseWith(nil),
				onDemand: leg.onDemand,
				opts:     []ServerOption{WithInputValidationInsideMiddleware(), rewritingMiddleware(leg.rewrite)},
			})
			text, isError := hookAnswer(t, hookCall(t, srv, leg.sent, false))
			hooks, handlers := runs.counts()
			if !leg.refused {
				assert.Equal(t, "ran", text)
				assert.False(t, isError)
				assert.Zero(t, hooks, "the rewrite was refused")
				assert.Equal(t, 1, handlers)
				return
			}
			assert.True(t, isError, "the rewrite passed: %s", text)
			assert.Zero(t, handlers, "the handler ran on a refusal")
			require.Equal(t, 1, hooks)
			runs.mu.Lock()
			defer runs.mu.Unlock()
			// The rewrite is read as a round trip, as under a hook before
			// the call: its number arrives as a json.Number.
			assert.Equal(t, map[string]any{"n": json.Number("11")}, runs.args[0].Effective)
			assert.Equal(t, json.RawMessage(leg.sent), runs.args[0].Raw)
			require.Len(t, runs.failures[0].Violations, 1)
			assert.Equal(t, "maximum", runs.failures[0].Violations[0].Keyword)
		})
	}
}

// A middleware that answers without calling the rest of the chain answers
// the call: nothing is validated, so the input validation handler is not
// called, and the handler does not run.
func TestInputValidationInsideMiddlewareShortCircuitSkips(t *testing.T) {
	srv, runs := hookServer(t, hookSetup{answer: refuseWith(nil), opts: []ServerOption{
		WithInputValidationInsideMiddleware(),
		WithToolHandlerMiddleware(func(ToolHandlerFunc) ToolHandlerFunc {
			return func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("answered"), nil
			}
		}),
	}})
	text, isError := hookAnswer(t, hookCall(t, srv, `{"n":11}`, false))
	assert.Equal(t, "answered", text)
	assert.False(t, isError)
	hooks, handlers := runs.counts()
	assert.Zero(t, hooks, "the hook was called for a call the middleware answered")
	assert.Zero(t, handlers)
}

// A fault of the input validation handler reaches the middleware as an
// error, and the client as an internal error without its detail, which the
// error hook sees.
func TestInputValidationInsideMiddlewareFaultIsInternalError(t *testing.T) {
	for name, leg := range map[string]struct {
		answer InputValidationHandler
		detail string
	}{
		"panic": {answer: func(context.Context, mcp.Tool, CallArguments, InputValidationFailure) (*mcp.CallToolResult, bool) {
			panic("boom")
		}, detail: "boom"},
		"forbidden result": {answer: refuseWith(&mcp.CallToolResult{Task: &mcp.ExtensionTask{}}), detail: "Task"},
	} {
		t.Run(name, func(t *testing.T) {
			chain := &chainRuns{}
			srv, runs := hookServer(t, hookSetup{answer: leg.answer, opts: []ServerOption{WithInputValidationInsideMiddleware(), recordingMiddleware(chain)}})
			out := hookCall(t, srv, `{"n":11}`, false)
			assert.Contains(t, out, `"code":-32603`)
			assert.NotContains(t, out, leg.detail)
			assert.NotContains(t, out, `"isError"`)

			chain.mu.Lock()
			require.Len(t, chain.errs, 1, "the middleware did not see the call")
			assert.ErrorContains(t, chain.errs[0], leg.detail)
			assert.Nil(t, chain.results[0])
			chain.mu.Unlock()

			runs.mu.Lock()
			defer runs.mu.Unlock()
			assert.Empty(t, runs.handled)
			require.Len(t, runs.errs, 1, "the error hook did not see the fault")
			assert.ErrorContains(t, runs.errs[0], leg.detail)
		})
	}
}

// Without WithInputValidationInsideMiddleware a refused call is answered
// before the middleware, which never sees it, and the input validation
// handler gets the request's context; a passing call reaches the middleware.
func TestInputValidationDefaultPlacementUnchanged(t *testing.T) {
	var mu sync.Mutex
	var hookCtx context.Context
	chain := &chainRuns{}
	srv, runs := hookServer(t, hookSetup{
		answer: func(ctx context.Context, _ mcp.Tool, _ CallArguments, _ InputValidationFailure) (*mcp.CallToolResult, bool) {
			mu.Lock()
			defer mu.Unlock()
			hookCtx = ctx
			return nil, true
		},
		opts: []ServerOption{recordingMiddleware(chain)},
	})
	text, isError := hookAnswer(t, hookCall(t, srv, `{"n":11}`, false))
	assert.True(t, isError)
	assert.True(t, strings.HasPrefix(text, "input schema validation failed: "), text)
	hooks, handlers := runs.counts()
	assert.Equal(t, 1, hooks)
	assert.Zero(t, handlers)
	chain.mu.Lock()
	assert.Empty(t, chain.sent, "the middleware saw a refused call")
	chain.mu.Unlock()
	mu.Lock()
	require.NotNil(t, hookCtx)
	assert.Nil(t, hookCtx.Value(chainKey{}), "the hook got the middleware's context")
	mu.Unlock()

	text, isError = hookAnswer(t, hookCall(t, srv, `{"n":1}`, false))
	assert.Equal(t, "ran", text)
	assert.False(t, isError)
	chain.mu.Lock()
	defer chain.mu.Unlock()
	assert.Len(t, chain.sent, 1, "the middleware did not see a passing call")
}

// The option leaves the 2025-11-25 task path as it is: a task with
// arguments that fail is refused before the task is created, so it takes no
// concurrency slot, and the tool middleware never sees it.
func TestInputValidationInsideMiddlewareLegacyTaskUnchanged(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	chain := &chainRuns{}
	srv, runs := hookServer(t, hookSetup{
		answer: refuseWith(mcp.NewToolResultText("mine")),
		block:  block,
		opts:   []ServerOption{WithInputValidationInsideMiddleware(), recordingMiddleware(chain), WithMaxConcurrentTasks(1)},
	})
	call := func(n any) mcp.CallToolRequest {
		return mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "t", Arguments: map[string]any{"n": n}, Task: &mcp.TaskParams{}}}
	}
	_, reqErr := srv.handleTaskAugmentedToolCall(t.Context(), 1, call(1))
	require.Nil(t, reqErr)

	created, reqErr := srv.handleTaskAugmentedToolCall(t.Context(), 2, call(11))
	require.Nil(t, reqErr, "the refused call was refused for the concurrency limit")
	result, reqErr := srv.handleTaskResult(t.Context(), 3, mcp.TaskResultRequest{Params: mcp.TaskResultParams{TaskId: created.Task.TaskId}})
	require.Nil(t, reqErr)
	assert.True(t, result.IsError)
	require.NotEmpty(t, result.Content)
	assert.Equal(t, "mine", result.Content[0].(mcp.TextContent).Text)
	hooks, _ := runs.counts()
	assert.Equal(t, 1, hooks)
	chain.mu.Lock()
	defer chain.mu.Unlock()
	for _, sent := range chain.sent {
		assert.NotEqual(t, 11, sent["n"], "the middleware saw the refused task")
	}
}

// Validation inside the middleware costs a passing validated call at most
// one allocation, the link it adds to the chain, with an input validation
// handler as without: its arguments are not taken for a middleware's
// replacement and decoded again. A server without the option builds no link,
// so the chain's innermost handler is the tool's own. The middleware that
// looks is added as the server adds its own, since behind a user's the chain
// ends in a link of its own (rejoining), which costs either placement one
// allocation more and no other.
func TestInputValidationInsideMiddlewarePassingCallAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	handler := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	}
	for _, leg := range []struct{ name, schema, args string }{
		{"object", `{"type":"object","properties":{"limit":{"type":"integer","maximum":9007199254740992}}}`, `{"limit":5}`},
	} {
		t.Run(leg.name, func(t *testing.T) {
			msg := json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"limited","arguments":` + leg.args + `}}`)
			measure := func(opts ...ServerOption) (allocs float64, innermostIsHandler bool) {
				innermost := false
				srv := NewMCPServer("test", "1.0.0", append([]ServerOption{
					WithToolCapabilities(false),
					func(s *MCPServer) {
						s.appendToolMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
							innermost = reflect.ValueOf(next).Pointer() == reflect.ValueOf(handler).Pointer()
							return next
						})
					},
				}, opts...)...)
				srv.AddTool(mcp.NewToolWithRawSchema("limited", "", json.RawMessage(leg.schema)), handler)
				ctx := t.Context()
				out, err := json.Marshal(srv.HandleMessage(ctx, msg))
				require.NoError(t, err)
				require.Contains(t, string(out), `"text":"ok"`)
				innermostIsHandler = innermost
				return testing.AllocsPerRun(1000, func() { srv.HandleMessage(ctx, msg) }), innermostIsHandler
			}
			none, noneDirect := measure()
			plain, plainDirect := measure(WithInputSchemaValidation())
			inside, insideDirect := measure(WithInputValidationInsideMiddleware())
			hooked, _ := measure(WithInputValidationInsideMiddleware(), WithInputValidationHandler(refuseWith(nil)))
			pass := WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc { return next })
			plainBehindUser, _ := measure(WithInputSchemaValidation(), pass)
			insideBehindUser, _ := measure(WithInputValidationInsideMiddleware(), pass)
			t.Logf("allocations per passing tools/call: %v unvalidated, %v validated before the middleware, %v inside, %v inside with a hook", none, plain, inside, hooked)

			assert.True(t, noneDirect, "an unvalidated server built a validation link")
			assert.True(t, plainDirect, "a server validating before the middleware built a validation link")
			assert.False(t, insideDirect, "the option built no validation link")
			assert.LessOrEqual(t, inside, plain+1, "validation inside the middleware costs a passing call more than one allocation")
			assert.Equal(t, inside, hooked, "a hook costs a passing call")
			assert.Equal(t, plain+1, plainBehindUser, "a user's middleware costs a call validated before it other than its one link")          //nolint:testifylint // whole counts
			assert.Equal(t, inside+1, insideBehindUser, "a user's middleware costs a call validated inside the chain other than its one link") //nolint:testifylint // whole counts
		})
	}
}

// inPlaceMiddleware is a tool handler middleware that sets n to value in the
// call's own map, changing it in place.
func inPlaceMiddleware(value any) ServerOption {
	return WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
		return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if m := r.GetArguments(); m != nil {
				m["n"] = value
			}
			return next(ctx, r)
		}
	})
}

// A middleware that hands down a new map has it validated, however the
// client wrote its numbers. A change made in place is pinned by
// TestInputValidationInsideMiddlewareInPlaceChangeAsBound.
func TestInputValidationInsideMiddlewareInPlaceChange(t *testing.T) {
	for _, leg := range []struct {
		name string
		sent string
		set  float64
		ran  bool
	}{
		{name: "new map to invalid, exact", sent: `{"n":1}`, set: 11},
		{name: "new map to invalid, an exponent sent", sent: `{"n":1e0}`, set: 11},
		{name: "new map to valid, an exponent sent", sent: `{"n":11e0}`, set: 1, ran: true},
	} {
		t.Run(leg.name, func(t *testing.T) {
			srv, runs := hookServer(t, hookSetup{opts: []ServerOption{WithInputValidationInsideMiddleware(), rewritingMiddleware(map[string]any{"n": leg.set})}})
			text, isError := hookAnswer(t, hookCall(t, srv, leg.sent, false))
			_, handlers := runs.counts()
			if !leg.ran {
				assert.True(t, isError, "the call ran: %s", text)
				assert.Zero(t, handlers)
				return
			}
			assert.Equal(t, "ran", text)
			require.Equal(t, 1, handlers)
			runs.mu.Lock()
			defer runs.mu.Unlock()
			assert.Equal(t, leg.set, runs.handled[0].GetFloat("n", 0), "the handler did not get the middleware's value")
		})
	}
}

// Under the option a middleware's change made in place is validated as the
// handler binds it, whatever numbers the client wrote, in either protocol
// era, on a tool that decodes its arguments at once or on demand, and a hook
// before the call that changes nothing leaves the verdict as it is: the
// getters and BindArguments read what validation judged. Mutant it catches:
// the call's mark left out of what tells validation to read the map (an
// inexact number sent with no hook then has the client's bytes judged).
func TestInputValidationInsideMiddlewareInPlaceChangeAsBound(t *testing.T) {
	for _, leg := range []struct {
		name string
		sent string
		set  float64
		ran  bool
	}{
		{name: "to invalid, exact", sent: `{"n":1}`, set: 11},
		{name: "to invalid, an exponent", sent: `{"n":1e0}`, set: 11},
		{name: "to invalid, 16 digits", sent: `{"n":1.000000000000000}`, set: 11},
		{name: "to invalid, an exponent elsewhere", sent: `{"n":1,"m":1e0}`, set: 11},
		{name: "to invalid, 16 digits elsewhere", sent: `{"n":1,"m":0.1000000000000000055511151231257827}`, set: 11},
		{name: "to invalid, past 2^53 elsewhere", sent: `{"n":1,"m":9007199254740993}`, set: 11},
		{name: "to valid, exact", sent: `{"n":11}`, set: 1, ran: true},
		{name: "to valid, an exponent", sent: `{"n":11e0}`, set: 1, ran: true},
		{name: "to valid, past 2^53", sent: `{"n":9007199254740993}`, set: 1, ran: true},
	} {
		for _, modern := range []bool{false, true} {
			for _, hook := range hookKinds {
				for _, onDemand := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/modern=%v/hook=%s/onDemand=%v", leg.name, modern, hook, onDemand), func(t *testing.T) {
						setup := hookSetup{onDemand: onDemand, before: beforeHookOf(hook), opts: []ServerOption{WithInputValidationInsideMiddleware(), inPlaceMiddleware(leg.set)}}
						srv, runs := hookServer(t, setup)
						params := `{"name":"t","arguments":` + leg.sent
						if modern {
							meta, err := json.Marshal(modernMeta())
							require.NoError(t, err)
							params += `,"_meta":` + string(meta)
						}
						out, err := json.Marshal(srv.HandleMessage(t.Context(), json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+params+`}}`)))
						require.NoError(t, err)
						text, isError := hookAnswer(t, string(out))
						_, handlers := runs.counts()
						if !leg.ran {
							assert.True(t, isError, "the middleware's change passed: %s", text)
							assert.Zero(t, handlers)
							return
						}
						assert.Equal(t, "ran", text, "answer: %s", out)
						require.Equal(t, 1, handlers)
						runs.mu.Lock()
						handled := runs.handled[0]
						runs.mu.Unlock()
						assert.Equal(t, leg.set, handled.GetFloat("n", 0), "the getters did not read the middleware's value")
						var bound struct {
							N float64 `json:"n"`
						}
						require.NoError(t, handled.BindArguments(&bound))
						assert.Equal(t, leg.set, bound.N, "BindArguments did not bind the middleware's value")
					})
				}
			}
		}
	}
}

// hookKinds are the hooks before the call no verdict may depend on: none,
// one that does nothing and one that only reads the arguments.
var hookKinds = []string{"none", "empty", "read"}

// beforeHookOf returns the hook before the call hookKinds names, or
// "replace", one that hands down a new map; nil for none.
func beforeHookOf(kind string) func(*mcp.CallToolRequest) {
	switch kind {
	case "empty":
		return func(*mcp.CallToolRequest) {}
	case "read":
		return func(r *mcp.CallToolRequest) { _ = r.GetArguments() }
	case "replace":
		// A map the bytes sent do not hold, valid under hookSchema.
		return func(r *mcp.CallToolRequest) { r.Params.Arguments = map[string]any{"n": 3.0} }
	}
	return nil
}

// Under the option bytes a hook left that do not decode, which a middleware
// then rewrote in their own array, are validated as BindArguments binds
// them. Mutant it catches: the rewrite told by a sum the undecodable bytes
// skip.
func TestInputValidationInsideMiddlewareRewritesUndecodableHookBytes(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		t.Run(fmt.Sprintf("onDemand=%v", onDemand), func(t *testing.T) {
			srv, runs := hookServer(t, hookSetup{
				onDemand: onDemand,
				before:   func(r *mcp.CallToolRequest) { r.Params.RawArguments = json.RawMessage(`{"n":1e999}`) },
				opts: []ServerOption{WithInputValidationInsideMiddleware(), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
					return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						copy(r.Params.RawArguments, `{"n":11.00}`)
						return next(ctx, r)
					}
				})},
			})
			text, isError := hookAnswer(t, hookCall(t, srv, `{"n":1}`, false))
			assert.True(t, isError, "the rewritten bytes passed: %s", text)
			// hookSchema requires n: an empty object judged in their place
			// is refused too, for another reason.
			assert.Contains(t, text, "maximum")
			_, handlers := runs.counts()
			assert.Zero(t, handlers)
		})
	}
}

// Under the option a task-augmented call whose middleware changes the
// arguments in place is validated again inside its chain, a regular tool's
// as a task and a task tool's, so that what the handler binds and reads is
// what was judged, also after a hook that replaced the map; a refusal there
// is the task's result. Mutants it catches: the task chains built without
// the link, and the link taking a call whose map a hook replaced for
// unchanged (the handler binds 11).
func TestInputValidationInsideMiddlewareTaskChains(t *testing.T) {
	for _, leg := range []struct {
		set float64
		ran bool
	}{{set: 11}, {set: 2, ran: true}} {
		for _, taskTool := range []bool{false, true} {
			for _, hook := range append(slices.Clip(hookKinds), "replace") {
				t.Run(fmt.Sprintf("set=%v/taskTool=%v/hook=%s", leg.set, taskTool, hook), func(t *testing.T) {
					var srv *MCPServer
					bound := make(chan float64, 1)
					if taskTool {
						srv = taskToolServer(beforeHookOf(hook), nil, inPlaceTaskMiddleware(leg.set), bound)
					} else {
						var runs *hookRuns
						srv, runs = hookServer(t, hookSetup{before: beforeHookOf(hook), opts: []ServerOption{WithInputValidationInsideMiddleware(), inPlaceMiddleware(leg.set)}})
						defer func() {
							_, handlers := runs.counts()
							if !leg.ran {
								assert.Zero(t, handlers)
								return
							}
							require.Equal(t, 1, handlers)
							runs.mu.Lock()
							handled := runs.handled[0]
							runs.mu.Unlock()
							var b struct {
								N float64 `json:"n"`
							}
							require.NoError(t, handled.BindArguments(&b))
							assert.Equal(t, leg.set, b.N)
						}()
					}
					text, isError := hookAnswer(t, hookCall(t, srv, `{"n":1}`, true))
					if !leg.ran {
						assert.True(t, isError, "the task's middleware change passed: %s", text)
						assert.Contains(t, text, "maximum")
						if taskTool {
							assert.Empty(t, bound, "the task tool's handler ran")
						}
						return
					}
					assert.False(t, isError, "answer: %s", text)
					if taskTool {
						assert.Equal(t, leg.set, <-bound)
					}
				})
			}
		}
	}
}

// taskToolServer returns a server under the option whose task tool "t", of
// hookSchema, sends the n it binds on bound, behind mw, with before as a
// hook before the call and answer as the input validation handler, each
// when set.
func taskToolServer(before func(*mcp.CallToolRequest), answer InputValidationHandler, mw TaskToolHandlerMiddleware, bound chan<- float64) *MCPServer {
	opts := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true), WithInputValidationInsideMiddleware()}
	if before != nil {
		hooks := &Hooks{}
		hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { before(r) })
		opts = append(opts, WithHooks(hooks))
	}
	if answer != nil {
		opts = append(opts, WithInputValidationHandler(answer))
	}
	srv := NewMCPServer("test", "1.0.0", opts...)
	tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(hookSchema))
	tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportRequired}
	srv.AddTaskTool(tool, func(_ context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
		var b struct {
			N float64 `json:"n"`
		}
		if err := r.BindArguments(&b); err != nil {
			return nil, err
		}
		bound <- b.N
		return &mcp.CreateTaskResult{Content: []mcp.Content{mcp.NewTextContent("ran")}}, nil
	})
	srv.UseForTaskTools(mw)
	return srv
}

// inPlaceTaskMiddleware is a task tool middleware that sets n to value in the
// call's own map, changing it in place.
func inPlaceTaskMiddleware(value any) TaskToolHandlerMiddleware {
	return func(next TaskToolHandlerFunc) TaskToolHandlerFunc {
		return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			if m := r.GetArguments(); m != nil {
				m["n"] = value
			}
			return next(ctx, r)
		}
	}
}

// Under the option a task call no middleware of its chain changed is
// validated once, before its task is created: an input validation handler
// that lets it through is asked once, whether the client sent arguments or
// left them out, whatever hook ran before the call, one that replaced the
// map with one the bytes do not hold included. Mutant it catches: the task's link judging every call again.
func TestInputValidationInsideMiddlewareTaskAsksOnce(t *testing.T) {
	for _, sent := range []string{"", `{"n":11}`} {
		for _, taskTool := range []bool{false, true} {
			for _, hook := range []string{"none", "empty", "read", "replace"} {
				t.Run(fmt.Sprintf("sent=%s/taskTool=%v/hook=%s", sent, taskTool, hook), func(t *testing.T) {
					before := beforeHookOf(hook)
					if hook == "replace" {
						before = func(r *mcp.CallToolRequest) { r.Params.Arguments = map[string]any{"n": 12.0} }
					}
					var asked atomic.Int32
					answer := func(context.Context, mcp.Tool, CallArguments, InputValidationFailure) (*mcp.CallToolResult, bool) {
						asked.Add(1)
						return nil, false
					}
					var srv *MCPServer
					if taskTool {
						srv = taskToolServer(before, answer, func(next TaskToolHandlerFunc) TaskToolHandlerFunc {
							return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) { return next(ctx, r) }
						}, make(chan float64, 1))
					} else {
						srv, _ = hookServer(t, hookSetup{before: before, answer: answer, opts: []ServerOption{WithInputValidationInsideMiddleware(), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
							return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) { return next(ctx, r) }
						})}})
					}
					text, isError := hookAnswer(t, hookCall(t, srv, sent, true))
					assert.False(t, isError, "answer: %s", text)
					assert.Equal(t, int32(1), asked.Load(), "the input validation handler was asked again")
				})
			}
		}
	}
}

// A refusal of the input validation handler inside a task's chain keeps the
// structured content it set as bytes, as one before the task does. Mutant it
// catches: a task tool's refusal carried without RawStructuredContent.
func TestInputValidationInsideMiddlewareTaskRefusalKeepsStructuredContent(t *testing.T) {
	answer := func(context.Context, mcp.Tool, CallArguments, InputValidationFailure) (*mcp.CallToolResult, bool) {
		return &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent("nope")}, RawStructuredContent: json.RawMessage(`{"why":"x"}`)}, true
	}
	for _, taskTool := range []bool{false, true} {
		t.Run(fmt.Sprintf("taskTool=%v", taskTool), func(t *testing.T) {
			var srv *MCPServer
			if taskTool {
				srv = taskToolServer(nil, answer, inPlaceTaskMiddleware(11.0), make(chan float64, 1))
			} else {
				srv, _ = hookServer(t, hookSetup{answer: answer, opts: []ServerOption{WithInputValidationInsideMiddleware(), inPlaceMiddleware(11.0)}})
			}
			out := hookCall(t, srv, `{"n":1}`, true)
			text, isError := hookAnswer(t, out)
			assert.True(t, isError)
			assert.Equal(t, "nope", text)
			assert.Contains(t, out, `"structuredContent":{"why":"x"}`)
		})
	}
}

// Under the option bytes a middleware left that bind, which fail, and the
// map the getters read beside them, which fails too, are judged together:
// the input validation handler is asked once, about the violations of both,
// so that one that lets the bytes' failure through still sees the map's.
// Mutant it catches: the map left unjudged once the bytes failed (the
// handler lets the call run and the getters read 11).
func TestInputValidationInsideMiddlewareBytesAndMapAskOnce(t *testing.T) {
	refuseMaximum := func(_ context.Context, _ mcp.Tool, _ CallArguments, failure InputValidationFailure) (*mcp.CallToolResult, bool) {
		return nil, slices.ContainsFunc(failure.Violations, func(v InputViolation) bool { return v.Keyword == "maximum" })
	}
	for _, leg := range []struct {
		bytes, keyword string
		maximums       int
	}{
		{`{"n":5.5}`, "type", 1},
		{`{}`, "required", 1},
		{`{"n":"5"}`, "type", 1},
		// The same violation, at the same place with the same value, is
		// listed once, however the bytes write the number; with another
		// value there it is another violation.
		{`{"n":11}`, "maximum", 1},
		{`{"n":11.0}`, "maximum", 1},
		{`{"n":1.1e1}`, "maximum", 1},
		{`{"n":12}`, "maximum", 2},
	} {
		for _, onDemand := range []bool{false, true} {
			for _, hook := range hookKinds {
				t.Run(fmt.Sprintf("%s/onDemand=%v/hook=%s", leg.bytes, onDemand, hook), func(t *testing.T) {
					srv, runs := hookServer(t, hookSetup{onDemand: onDemand, before: beforeHookOf(hook), answer: refuseMaximum, opts: []ServerOption{
						WithInputValidationInsideMiddleware(),
						WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
							return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
								r.Params.RawArguments = json.RawMessage(leg.bytes)
								return next(ctx, r)
							}
						}),
					}})
					text, isError := hookAnswer(t, hookCall(t, srv, `{"n":11}`, false))
					assert.True(t, isError, "the map's maximum went unjudged: %s", text)
					assert.Contains(t, text, "maximum")
					asked, handlers := runs.counts()
					assert.Zero(t, handlers)
					require.Equal(t, 1, asked, "the input validation handler is asked once a call")
					runs.mu.Lock()
					failure := runs.failures[0]
					runs.mu.Unlock()
					keywords := make([]string, 0, len(failure.Violations))
					for _, v := range failure.Violations {
						keywords = append(keywords, v.Keyword)
					}
					assert.Contains(t, keywords, "maximum")
					assert.Contains(t, keywords, leg.keyword)
					if leg.keyword == "maximum" {
						assert.Equal(t, slices.Repeat([]string{"maximum"}, leg.maximums), keywords)
						assert.Equal(t, leg.maximums, strings.Count(text, "maximum"), text)
					}
				})
			}
		}
	}
	// The bytes fail as the float64 they are judged as, or as written, and
	// the map as written. The same violation, at the same place with an
	// equal value, is listed once, the bytes' line naming the number they
	// sent; one with another value there is listed twice, though its reason
	// does not show the value, and the text gives that line once: the text
	// is the handler's list, a line it holds twice once. Mutant it catches:
	// the text joined from each failure's own lines, comparing the object a
	// propertyNames violation is of, not the name.
	for _, leg := range []struct {
		name, schema, bytes, sent string
		lines                     []string
	}{
		{"floatPass", `{"type":"object","properties":{"x":{"type":"number","exclusiveMaximum":1}}}`,
			`{"x":0.999999999999999999999}`, `{"x":0.99999999999999999999}`,
			[]string{"/x: exclusiveMaximum: got 1, want 1 (sent 0.999999999999999999999, judged as the float64 1)"}},
		{"uniqueItemsOtherValue", `{"type":"object","properties":{"ids":{"uniqueItems":true}}}`,
			`{"ids":[9007199254740993,9007199254740992]}`, `{"ids":[1,1]}`,
			[]string{"/ids: items at 0 and 1 are equal (/ids/0 sent 9007199254740993, judged as the float64 9007199254740992)", "/ids: items at 0 and 1 are equal"}},
		{"enumOtherValue", `{"type":"object","properties":{"x":{"enum":[9007199254740993,"s"]}}}`,
			`{"x":9007199254740993}`, `{"x":5}`,
			[]string{"/x: value must be one of 9007199254740993, 's' (sent 9007199254740993, judged as the float64 9007199254740992)", "/x: value must be one of 9007199254740993, 's'"}},
		// Under propertyNames the value is the property's name, whatever
		// else the object holds: the same name is one violation, another
		// name another, though the lines read alike.
		{"propertyNamesOtherMember", `{"type":"object","properties":{"o":{"propertyNames":{"maxLength":3}}}}`,
			`{"o":{"aaaa":2}}`, `{"o":{"aaaa":1}}`,
			[]string{"<root>: maxLength: got 4, want 3"}},
		{"propertyNamesAtTheRoot", `{"type":"object","propertyNames":{"pattern":"^[a-z]+$"}}`,
			`{"A":1}`, `{"A":2}`,
			[]string{"<root>: 'A' does not match pattern '^[a-z]+$'"}},
		{"propertyNamesOtherName", `{"type":"object","properties":{"o":{"propertyNames":{"maxLength":3}}}}`,
			`{"o":{"aaaa":1}}`, `{"o":{"bbbb":1}}`,
			[]string{"<root>: maxLength: got 4, want 3", "<root>: maxLength: got 4, want 3"}},
	} {
		t.Run(leg.name, func(t *testing.T) {
			var failures []InputValidationFailure
			for _, answer := range []InputValidationHandler{nil, func(_ context.Context, _ mcp.Tool, _ CallArguments, f InputValidationFailure) (*mcp.CallToolResult, bool) {
				failures = append(failures, f)
				return nil, false
			}} {
				opts := []ServerOption{WithToolCapabilities(false), WithInputValidationInsideMiddleware(), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
					return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						r.Params.RawArguments = json.RawMessage(leg.bytes)
						return next(ctx, r)
					}
				})}
				if answer != nil {
					opts = append(opts, WithInputValidationHandler(answer))
				}
				srv := NewMCPServer("test", "1.0.0", opts...)
				srv.AddTools(ServerTool{Tool: mcp.NewToolWithRawSchema("t", "", json.RawMessage(leg.schema)), Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return mcp.NewToolResultText("ran"), nil
				}})
				text, isError := hookAnswer(t, hookCall(t, srv, leg.sent, false))
				if answer == nil {
					var lines []string
					for _, line := range leg.lines {
						if !slices.Contains(lines, line) {
							lines = append(lines, line)
						}
					}
					assert.True(t, isError, text)
					assert.Equal(t, "input schema validation failed: "+strings.Join(lines, "; "), text)
				}
			}
			require.Len(t, failures, 1, "the input validation handler is asked once a call")
			messages := make([]string, 0, len(failures[0].Violations))
			for _, v := range failures[0].Violations {
				messages = append(messages, v.Message)
			}
			assert.ElementsMatch(t, leg.lines, messages, "the handler lists what the text gives")
		})
	}
}

// Under the option a middleware that clears RawArguments of a call to a tool
// that reads its arguments on demand leaves BindArguments binding none, while
// the getters still read the arguments sent: both are judged, the bind as an
// empty object, so a required member the bind lacks is refused, as validation
// before the middleware refuses it. At once the map binds, and the call
// runs. Mutant it catches: only the getters' map judged (a typed handler
// binds a zero n).
func TestInputValidationInsideMiddlewareClearedBytesBindNone(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		for _, hook := range hookKinds {
			t.Run(fmt.Sprintf("onDemand=%v/hook=%s", onDemand, hook), func(t *testing.T) {
				srv, runs := hookServer(t, hookSetup{onDemand: onDemand, before: beforeHookOf(hook), opts: []ServerOption{
					WithInputValidationInsideMiddleware(),
					WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
						return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							r.Params.RawArguments = nil
							return next(ctx, r)
						}
					}),
				}})
				text, isError := hookAnswer(t, hookCall(t, srv, `{"n":5}`, false))
				_, handlers := runs.counts()
				if onDemand {
					assert.True(t, isError, "the bind of none went unjudged: %s", text)
					assert.Contains(t, text, "missing property 'n'")
					assert.Zero(t, handlers)
					return
				}
				assert.False(t, isError, "answer: %s", text)
				require.Equal(t, 1, handlers)
				runs.mu.Lock()
				handled := runs.handled[0]
				runs.mu.Unlock()
				var b struct {
					N float64 `json:"n"`
				}
				require.NoError(t, handled.BindArguments(&b))
				assert.Equal(t, 5.0, b.N) //nolint:testifylint // a whole number
			})
		}
	}
}

// Under the option a task's middleware that puts back, in a map a hook
// before the call changed, the values the client sent has those bytes bind
// again, which validation before the task never judged: the task's chain
// judges them. Mutant it catches: the task's link skipping a call whose
// bytes bind as sent, though validation before the task read a hook's map.
func TestInputValidationInsideMiddlewareTaskRestoredAfterHook(t *testing.T) {
	clamp := func(r *mcp.CallToolRequest) { r.GetArguments()["n"] = 1.0 }
	restores := map[string]func(r *mcp.CallToolRequest){
		"in place": func(r *mcp.CallToolRequest) { r.GetArguments()["n"] = 11.0 },
		"decoded again": func(r *mcp.CallToolRequest) {
			var m map[string]any
			if json.Unmarshal(r.Params.RawArguments, &m) == nil {
				r.Params.Arguments = m
			}
		},
	}
	for name, restore := range restores {
		for _, taskTool := range []bool{false, true} {
			for _, onDemand := range []bool{false, true} {
				if taskTool && onDemand {
					continue
				}
				t.Run(fmt.Sprintf("%s/taskTool=%v/onDemand=%v", name, taskTool, onDemand), func(t *testing.T) {
					bound := make(chan float64, 1)
					var srv *MCPServer
					var runs *hookRuns
					if taskTool {
						srv = taskToolServer(clamp, nil, func(next TaskToolHandlerFunc) TaskToolHandlerFunc {
							return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
								restore(&r)
								return next(ctx, r)
							}
						}, bound)
					} else {
						srv, runs = hookServer(t, hookSetup{onDemand: onDemand, before: clamp, opts: []ServerOption{
							WithInputValidationInsideMiddleware(),
							WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
								return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
									restore(&r)
									return next(ctx, r)
								}
							}),
						}})
					}
					text, isError := hookAnswer(t, hookCall(t, srv, `{"n":11}`, true))
					assert.True(t, isError, "the bytes sent bound unjudged: %s", text)
					assert.Contains(t, text, "maximum")
					if taskTool {
						assert.Empty(t, bound, "the task tool's handler ran")
						return
					}
					_, handlers := runs.counts()
					assert.Zero(t, handlers)
				})
			}
		}
	}
}

// whatBindsSchema wants n, o.n and each of a at most 10.
const whatBindsSchema = `{"type":"object","properties":{"n":{"type":"number","maximum":10},"o":{"type":"object","properties":{"n":{"type":"number","maximum":10}}},"a":{"type":"array","items":{"type":"number","maximum":10}}}}`

// Under the option what BindArguments binds is validated, whatever a
// middleware did to the call: bytes it rewrote in their own array, bytes it
// replaced, a request it built around new bytes, and a nested map or slice
// it changed in place, in either protocol era, on a tool that decodes its
// arguments at once or on demand, with no hook before the call, one that
// does nothing or one that only reads the arguments. The map the getters
// read is validated too, the arguments sent that a cleared RawArguments
// leaves them among them. Mutant it catches: the bytes BindArguments binds
// left unjudged when they are not the ones the map was decoded from (every
// bytes leg runs, binding 11 or 9e9).
func TestInputValidationInsideMiddlewareJudgesWhatBinds(t *testing.T) {
	for _, leg := range []struct {
		name   string
		sent   string
		change func(mcp.CallToolRequest) mcp.CallToolRequest
		// ran is set for a call that runs, binding bound as n; a bound below
		// zero is not checked.
		ran   bool
		bound float64
	}{
		{name: "bytes rewritten in place, an exponent", sent: `{"n":1e0}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			copy(r.Params.RawArguments, `{"n":9e9}`)
			return r
		}},
		{name: "read, then bytes rewritten in place, an exponent", sent: `{"n":1e0}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			_ = r.GetArguments()
			copy(r.Params.RawArguments, `{"n":9e9}`)
			return r
		}},
		{name: "bytes cleared, invalid sent", sent: `{"n":11}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			r.Params.RawArguments = nil
			return r
		}},
		{name: "bytes cleared, valid sent", sent: `{"n":1}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			r.Params.RawArguments = nil
			return r
		}, ran: true, bound: -1},
		{name: "bytes rewritten in place, exact", sent: `{"n": 1}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			copy(r.Params.RawArguments, `{"n":11}`)
			return r
		}},
		{name: "bytes replaced, exact sent", sent: `{"n":1}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			r.Params.RawArguments = json.RawMessage(`{"n":11}`)
			return r
		}},
		{name: "bytes replaced, an exponent sent", sent: `{"n":1e0}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			r.Params.RawArguments = json.RawMessage(`{"n":11}`)
			return r
		}},
		{name: "request built around new bytes", sent: `{"n":1e0}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			return mcp.CallToolRequest{Params: mcp.CallToolParams{Name: r.Params.Name, RawArguments: json.RawMessage(`{"n":11}`)}}
		}},
		{name: "nested map in place, an exponent elsewhere", sent: `{"o":{"n":1},"m":1e0}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			r.GetArguments()["o"].(map[string]any)["n"] = 11.0
			return r
		}},
		{name: "nested slice in place, an exponent elsewhere", sent: `{"a":[1],"m":1e0}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			r.GetArguments()["a"].([]any)[0] = 11.0
			return r
		}},
		{name: "bytes sent invalid, replaced to valid", sent: `{"n":11}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			r.Params.RawArguments = json.RawMessage(`{"n":1}`)
			return r
		}},
		{name: "bytes rewritten in place to valid", sent: `{"n":2e0}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			copy(r.Params.RawArguments, `{"n":1e0}`)
			return r
		}, ran: true, bound: 1},
		{name: "bytes replaced to valid", sent: `{"n":2}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			r.Params.RawArguments = json.RawMessage(`{"n":1}`)
			return r
		}, ran: true, bound: 1},
		{name: "request built around new valid bytes", sent: `{"n":2e0}`, change: func(r mcp.CallToolRequest) mcp.CallToolRequest {
			return mcp.CallToolRequest{Params: mcp.CallToolParams{Name: r.Params.Name, RawArguments: json.RawMessage(`{"n":1}`)}}
		}, ran: true, bound: 1},
	} {
		for _, modern := range []bool{false, true} {
			for _, hook := range hookKinds {
				for _, onDemand := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/modern=%v/hook=%s/onDemand=%v", leg.name, modern, hook, onDemand), func(t *testing.T) {
						opts := []ServerOption{WithToolCapabilities(false), WithInputValidationInsideMiddleware(),
							WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
								return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
									return next(ctx, leg.change(r))
								}
							})}
						if before := beforeHookOf(hook); before != nil {
							hooks := &Hooks{}
							hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { before(r) })
							opts = append(opts, WithHooks(hooks))
						}
						srv := NewMCPServer("test", "1.0.0", opts...)
						var bound struct {
							N float64 `json:"n"`
						}
						var bindErr error
						ran := false
						srv.AddTools(ServerTool{
							Tool:              mcp.NewToolWithRawSchema("t", "", json.RawMessage(whatBindsSchema)),
							ArgumentsOnDemand: onDemand,
							Handler: func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
								ran = true
								bindErr = r.BindArguments(&bound)
								return mcp.NewToolResultText("ran"), nil
							},
						})
						params := `{"name":"t","arguments":` + leg.sent
						if modern {
							meta, err := json.Marshal(modernMeta())
							require.NoError(t, err)
							params += `,"_meta":` + string(meta)
						}
						out, err := json.Marshal(srv.HandleMessage(t.Context(), json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+params+`}}`)))
						require.NoError(t, err)
						text, isError := hookAnswer(t, string(out))
						if !leg.ran {
							assert.True(t, isError, "the call ran, binding %v: %s", bound.N, text)
							assert.False(t, ran, "the handler ran, binding %v", bound.N)
							return
						}
						assert.Equal(t, "ran", text, "answer: %s", out)
						require.True(t, ran)
						require.NoError(t, bindErr)
						if leg.bound >= 0 {
							assert.Equal(t, leg.bound, bound.N)
						}
					})
				}
			}
		}
	}
}

// Under the option a hook before the call still has the arguments it left
// validated, however the client wrote its numbers.
func TestInputValidationInsideMiddlewareBeforeHookRewrite(t *testing.T) {
	for _, sent := range []string{`{"n":1}`, `{"n":1e0}`} {
		t.Run(sent, func(t *testing.T) {
			srv, runs := hookServer(t, hookSetup{
				before: func(r *mcp.CallToolRequest) { r.Params.Arguments = map[string]any{"n": float64(11)} },
				opts:   []ServerOption{WithInputValidationInsideMiddleware()},
			})
			text, isError := hookAnswer(t, hookCall(t, srv, sent, false))
			assert.True(t, isError, "the hook's arguments passed: %s", text)
			_, handlers := runs.counts()
			assert.Zero(t, handlers)
		})
	}
}

// A call whose arguments a middleware replaced is validated as a round trip
// and marked as one, as under a hook before the call: the strict integer
// getter then refuses a number the round trip may have rounded, here a
// 16-digit literal that the schema's maximum of 2^53 would refuse unrounded.
func TestInputValidationInsideMiddlewareMarksTheRewrite(t *testing.T) {
	var got error
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false),
		WithInputValidationInsideMiddleware(),
		WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
			return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				clone := map[string]any{"added": true}
				maps.Copy(clone, r.GetArguments())
				r.Params.Arguments = clone
				return next(ctx, r)
			}
		}))
	srv.AddTool(mcp.NewToolWithRawSchema("w", "", json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer","maximum":9007199254740992}}}`)),
		func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_, got = r.RequireWholeInt("n")
			return mcp.NewToolResultText("ran"), nil
		})
	out, err := json.Marshal(srv.HandleMessage(t.Context(), json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"w","arguments":{"n":9007199254740993}}}`)))
	require.NoError(t, err)
	require.Contains(t, string(out), `"text":"ran"`)
	assert.ErrorIs(t, got, mcp.ErrArgumentInexact, "the handler read the rounded number as exact")
}

// A middleware that replaces only RawArguments has the bytes it handed down
// validated as written, since BindArguments binds them, as a hook's are: the
// input validation handler is handed the failure, with those bytes as Raw.
func TestInputValidationInsideMiddlewareRawReplacement(t *testing.T) {
	srv, runs := hookServer(t, hookSetup{answer: refuseWith(nil), opts: []ServerOption{
		WithInputValidationInsideMiddleware(),
		WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
			return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				r.Params.RawArguments = json.RawMessage(`{"n":11e0}`)
				return next(ctx, r)
			}
		}),
	}})
	text, isError := hookAnswer(t, hookCall(t, srv, `{"n":1}`, false))
	assert.True(t, isError, "the replaced bytes passed: %s", text)
	hooks, handlers := runs.counts()
	assert.Equal(t, 1, hooks, "the replaced bytes were not validated")
	assert.Zero(t, handlers)
	runs.mu.Lock()
	defer runs.mu.Unlock()
	require.Len(t, runs.args, 1)
	assert.JSONEq(t, `{"n":11e0}`, string(runs.args[0].Raw))
}

// Without a middleware the client gets the same bytes whichever way
// validation is placed: refusals, limited ones, refusals beside an output
// schema, a hook that proceeds, faults, the cap on values and null.
func TestInputValidationPlacementsAnswerAlike(t *testing.T) {
	big := mcp.NewToolResultText(strings.Repeat("x", 4096))
	for name, leg := range map[string]struct {
		answer InputValidationHandler
		opts   []ServerOption
		args   string
	}{
		"default refusal":                        {args: `{"n":11}`},
		"default refusal, output schema":         {args: `{"n":11}`, opts: []ServerOption{WithOutputSchemaValidation()}},
		"hook refusal":                           {answer: refuseWith(mcp.NewToolResultText("mine")), args: `{"n":11}`},
		"hook refusal, limited":                  {answer: refuseWith(big), args: `{"n":11}`, opts: []ServerOption{WithToolResultSizeLimit(256)}},
		"default refusal, limited":               {args: `{"n":11,"pad":"` + strings.Repeat("y", 2048) + `"}`, opts: []ServerOption{WithToolResultSizeLimit(64)}},
		"hook structured refusal, output schema": {answer: refuseWith(mcp.NewToolResultStructured(map[string]any{"ok": "nope"}, "nope")), args: `{"n":11}`, opts: []ServerOption{WithOutputSchemaValidation()}},
		"hook proceeds, output schema":           {answer: proceed, args: `{"n":11}`, opts: []ServerOption{WithOutputSchemaValidation()}},
		"hook panic": {answer: func(context.Context, mcp.Tool, CallArguments, InputValidationFailure) (*mcp.CallToolResult, bool) {
			panic("boom")
		}, args: `{"n":11}`},
		"hook forbidden result": {answer: refuseWith(&mcp.CallToolResult{RequestState: "x"}), args: `{"n":11}`},
		"too many values":       {args: `{"n":[1,2,3,4,5]}`, opts: []ServerOption{WithMaxValidatedValues(2)}},
		"null":                  {args: `null`},
	} {
		t.Run(name, func(t *testing.T) {
			var outs []string
			for _, inside := range []bool{false, true} {
				opts := append([]ServerOption{}, leg.opts...)
				if inside {
					opts = append(opts, WithInputValidationInsideMiddleware())
				}
				srv, _ := hookServer(t, hookSetup{answer: leg.answer, opts: opts})
				outs = append(outs, hookCall(t, srv, leg.args, false))
			}
			assert.Equal(t, outs[0], outs[1], "the answer differs inside the middleware")
			assert.NotContains(t, outs[0], `"text":"ran"`, "the leg reached the handler")
		})
	}
}

// When the bytes a middleware left fail and the map beside them cannot be
// encoded, the default text gives both under one prefix, the map's failure
// as a reason at the root, first, as the handler's list orders it; either
// alone reads as before. Mutant it catches: the map's own text joined as a
// reason, a second prefix inside the first.
func TestInputValidationInsideMiddlewareJoinedTextOnePrefix(t *testing.T) {
	srv, _ := hookServer(t, hookSetup{opts: []ServerOption{
		WithInputValidationInsideMiddleware(),
		WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
			return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				// Bytes rewritten in place bind as they stand, beside the map.
				copy(r.Params.RawArguments, `{"n":99}`)
				r.Params.Arguments = map[string]any{"n": math.NaN()}
				return next(ctx, r)
			}
		}),
	}})
	text, isError := hookAnswer(t, hookCall(t, srv, `{"n": 1}`, false))
	assert.True(t, isError, text)
	assert.Equal(t, "input schema validation failed: <root>: invalid arguments: json: unsupported value: NaN; /n: maximum: got 99, want 10", text)
	assert.Equal(t, 1, strings.Count(text, "input schema validation failed: "), text)
}

// ownDecoded is a request a middleware decoded itself from other arguments
// than r's: n 11, which hookSchema refuses.
func ownDecoded(t testing.TB, r mcp.CallToolRequest) mcp.CallToolRequest {
	var own mcp.CallToolRequest
	own.Request = r.Request
	require.NoError(t, json.Unmarshal([]byte(`{"name":"t","arguments":{"n":11}}`), &own.Params))
	return own
}

// Under the option a middleware that hands down a request it decoded itself
// from other bytes has them judged in the chain, a task's too, a task tool's
// and one of a tool that reads its arguments on demand, with a hook that
// reads them or none: its own decode's map holds its own bytes, not the
// ones validation before the task judged. Mutant it catches: a task's chain
// skipping a call whose map holds the bytes beside it, whatever bytes they
// are.
func TestInputValidationInsideMiddlewareOwnDecodeJudged(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		for _, hook := range []string{"none", "read"} {
			for _, task := range []bool{false, true} {
				t.Run(fmt.Sprintf("onDemand=%v/hook=%s/task=%v", onDemand, hook, task), func(t *testing.T) {
					srv, runs := hookServer(t, hookSetup{onDemand: onDemand, before: beforeHookOf(hook), opts: []ServerOption{
						WithInputValidationInsideMiddleware(),
						WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
							return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
								return next(ctx, ownDecoded(t, r))
							}
						}),
					}})
					text, isError := hookAnswer(t, hookCall(t, srv, `{"n":1}`, task))
					assert.True(t, isError, text)
					assert.Equal(t, "input schema validation failed: /n: maximum: got 11, want 10", text)
					_, handlers := runs.counts()
					assert.Zero(t, handlers, "the handler ran on arguments never judged")
				})
			}
		}
	}
	t.Run("taskTool", func(t *testing.T) {
		bound := make(chan float64, 1)
		srv := taskToolServer(nil, nil, func(next TaskToolHandlerFunc) TaskToolHandlerFunc {
			return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				return next(ctx, ownDecoded(t, r))
			}
		}, bound)
		text, isError := hookAnswer(t, hookCall(t, srv, `{"n":1}`, true))
		assert.True(t, isError, text)
		assert.Equal(t, "input schema validation failed: /n: maximum: got 11, want 10", text)
		assert.Empty(t, bound, "the task tool's handler bound arguments never judged")
	})
}

// Under the option the refusal of a call whose bytes and map both fail
// gives the list the input validation handler is given, line for line: the
// same violations in the same order, the same cap and the same count of the
// rest, but for a line the list holds twice, two violations at one place
// whose Message does not print the value, which the text gives once. A
// violation both fail before the validator reads them, nested too deep or
// past the values validated, is listed once. Mutants it catches: the text
// joined from each failure's own lines, a refusal of both before the
// validator listed twice, and a line printed twice.
func TestInputValidationInsideMiddlewareJoinedTextIsTheList(t *testing.T) {
	var props, sent12, bytes11 []string
	for i := 1; i <= 12; i++ {
		props = append(props, fmt.Sprintf(`"p%02d":{"type":"integer","maximum":10}`, i))
		sent12 = append(sent12, fmt.Sprintf(`"p%02d":12`, i))
		bytes11 = append(bytes11, fmt.Sprintf(`"p%02d":11`, i))
	}
	deep := strings.Repeat(`[`, 130) + `1` + strings.Repeat(`]`, 130)
	for _, leg := range []struct {
		name, schema, sent, bytes string
		opts                      []ServerOption
		// listed is how many violations the list holds, when the leg pins it.
		listed int
	}{
		{"overCap", `{"type":"object","properties":{` + strings.Join(props, ",") + `}}`, "{" + strings.Join(sent12, ",") + "}", "{" + strings.Join(bytes11, ",") + "}", nil, 10},
		{"bothTooDeep", hookSchema, `{"n":1,"a":` + deep + `}`, `{"n":1, "a":` + deep + `}`, nil, 1},
		{"bytesMaximumMapTooDeep", hookSchema, `{"n":1,"a":` + deep + `}`, `{"n":11}`, nil, 2},
		{"bothTooMany", hookSchema, `{"n":11,"a":[1,2,3,4,5]}`, `{"n":12,"a":[1,2,3,4,5,6]}`, []ServerOption{WithMaxValidatedValues(3)}, 1},
		{"contains", `{"type":"object","properties":{"x":{"contains":{"type":"string"}}}}`, `{"x":[1,3]}`, `{"x":[1,2]}`, nil, 2},
		{"sameLineTwice", `{"type":"object","properties":{"g":{"const":"z"}}}`, `{"g":"y"}`, `{"g":1}`, nil, 2},
	} {
		t.Run(leg.name, func(t *testing.T) {
			var failures []InputValidationFailure
			srv := NewMCPServer("test", "1.0.0", append([]ServerOption{WithToolCapabilities(false), WithInputValidationInsideMiddleware(),
				WithInputValidationHandler(func(_ context.Context, _ mcp.Tool, _ CallArguments, f InputValidationFailure) (*mcp.CallToolResult, bool) {
					failures = append(failures, f)
					return nil, true // the default refusal
				}),
				WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
					return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						r.Params.RawArguments = json.RawMessage(leg.bytes)
						return next(ctx, r)
					}
				})}, leg.opts...)...)
			srv.AddTools(ServerTool{Tool: mcp.NewToolWithRawSchema("t", "", json.RawMessage(leg.schema)), Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("ran"), nil
			}})
			text, isError := hookAnswer(t, hookCall(t, srv, leg.sent, false))
			assert.True(t, isError, text)
			require.Len(t, failures, 1)
			f := failures[0]
			assert.Len(t, f.Violations, leg.listed)
			lines := make([]string, 0, len(f.Violations)+1)
			for _, v := range f.Violations {
				if !slices.Contains(lines, v.Message) {
					lines = append(lines, v.Message)
				}
			}
			if f.Omitted > 0 {
				lines = append(lines, fmt.Sprintf("and %d more", f.Omitted))
			}
			assert.Equal(t, "input schema validation failed: "+strings.Join(lines, "; "), text)
		})
	}
}

// optionalSchema is hookSchema without wanting n.
const optionalSchema = `{"type":"object","properties":{"n":{"type":"integer","maximum":10}}}`

// taskChainServer serves the tool "t" under the option, wanting schema, as a
// regular tool that takes task augmentation, reading its arguments on demand
// when onDemand is set, or as a task tool, behind hook
// before the call and a middleware handing next what pass makes of the
// request; ran counts the handler's runs and asked the input validation
// handler's asks, which lets every failure through, when answer is set.
func taskChainServer(schema string, taskTool, onDemand, answer bool, hook func(*mcp.CallToolRequest), pass func(mcp.CallToolRequest) mcp.CallToolRequest) (srv *MCPServer, ran, asked *atomic.Int32) {
	ran, asked = &atomic.Int32{}, &atomic.Int32{}
	opts := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true), WithInputValidationInsideMiddleware()}
	if hook != nil {
		hooks := &Hooks{}
		hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { hook(r) })
		opts = append(opts, WithHooks(hooks))
	}
	if answer {
		opts = append(opts, WithInputValidationHandler(func(context.Context, mcp.Tool, CallArguments, InputValidationFailure) (*mcp.CallToolResult, bool) {
			asked.Add(1)
			return nil, false
		}))
	}
	tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(schema))
	if taskTool {
		srv = NewMCPServer("test", "1.0.0", opts...)
		tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportRequired}
		srv.AddTaskTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			ran.Add(1)
			return &mcp.CreateTaskResult{Content: []mcp.Content{mcp.NewTextContent("ran")}}, nil
		})
		srv.UseForTaskTools(func(next TaskToolHandlerFunc) TaskToolHandlerFunc {
			return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				return next(ctx, pass(r))
			}
		})
		return srv, ran, asked
	}
	srv = NewMCPServer("test", "1.0.0", append(opts, WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
		return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return next(ctx, pass(r))
		}
	}))...)
	tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
	srv.AddTools(ServerTool{Tool: tool, ArgumentsOnDemand: onDemand, Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ran.Add(1)
		return mcp.NewToolResultText("ran"), nil
	}})
	return srv, ran, asked
}

// Under the option a task's chain that hands down a copy of the bytes, in a
// request built around it or in place of the bytes, has the copy judged,
// though it holds what was judged before the task: a copy may bind what the
// call's own bytes did not, the arguments a hook cleared or bytes a hook left
// that do not decode. Mutant it catches: a task's call told unchanged by its
// bytes' content.
func TestInputValidationInsideMiddlewareTaskCopyJudged(t *testing.T) {
	builtCopy := func(r mcp.CallToolRequest) mcp.CallToolRequest {
		return mcp.CallToolRequest{Params: mcp.CallToolParams{Name: r.Params.Name, Task: r.Params.Task, RawArguments: bytes.Clone(r.Params.RawArguments)}}
	}
	copyAssigned := func(r mcp.CallToolRequest) mcp.CallToolRequest {
		r.Params.RawArguments = bytes.Clone(r.Params.RawArguments)
		return r
	}
	for _, leg := range []struct {
		name, sent string
		hook       func(*mcp.CallToolRequest)
		pass       func(mcp.CallToolRequest) mcp.CallToolRequest
	}{
		{"argumentsClearedBuiltCopy", `{"n":11}`, func(r *mcp.CallToolRequest) { r.Params.Arguments = nil }, builtCopy},
		{"undecodableCopyAssigned", `{"n":10}`, func(r *mcp.CallToolRequest) { r.Params.RawArguments = json.RawMessage(`{"n":1e999}`) }, copyAssigned},
		{"undecodableBuiltCopy", `{"n":10}`, func(r *mcp.CallToolRequest) { r.Params.RawArguments = json.RawMessage(`{"n":1e999}`) }, builtCopy},
	} {
		for _, taskTool := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/taskTool=%v", leg.name, taskTool), func(t *testing.T) {
				srv, ran, _ := taskChainServer(optionalSchema, taskTool, false, false, leg.hook, leg.pass)
				text, isError := hookAnswer(t, hookCall(t, srv, leg.sent, true))
				assert.True(t, isError, text)
				assert.Contains(t, text, "/n: maximum: got ")
				assert.Zero(t, ran.Load(), "the handler bound a copy never judged")
			})
		}
	}
}

// Under the option a task's chain that hands down a request a middleware
// decoded itself, given back the call's own bytes and map, the same array
// and the same map, has it judged: its decode's marks, not the call's, tell
// what binds, the client's bytes a hook set aside among them, which
// validation before the task never judged. Mutant it catches: a task's call
// told unchanged by its bytes and map alone.
func TestInputValidationInsideMiddlewareTaskOwnDecodeRestoredJudged(t *testing.T) {
	ownDecodeRestored := func(arguments string) func(mcp.CallToolRequest) mcp.CallToolRequest {
		return func(r mcp.CallToolRequest) mcp.CallToolRequest {
			var own mcp.CallToolRequest
			if err := json.Unmarshal([]byte(`{"method":"tools/call","params":{"name":"t","arguments":`+arguments+`}}`), &own); err != nil {
				panic(err)
			}
			own.Params.RawArguments, own.Params.Arguments, own.Params.Task = r.Params.RawArguments, r.Params.Arguments, r.Params.Task
			return own
		}
	}
	for _, leg := range []struct {
		name, schema, sent, own string
		hook                    func(*mcp.CallToolRequest)
	}{
		{"mapReplaced", optionalSchema, `{"n":11}`, `{"n":9}`, func(r *mcp.CallToolRequest) { r.Params.Arguments = map[string]any{"n": 9.0} }},
		{"mapReplacedRequired", hookSchema, `{"n":11}`, `{"n":9}`, func(r *mcp.CallToolRequest) { r.Params.Arguments = map[string]any{"n": 9.0} }},
		{"mapChangedInPlace", hookSchema, `{"n":11}`, `{"n":9}`, func(r *mcp.CallToolRequest) { r.GetArguments()["n"] = 9.0 }},
		{"argumentsCleared", optionalSchema, `{"n":11}`, `null`, func(r *mcp.CallToolRequest) { r.Params.Arguments = nil }},
		{"undecodable", optionalSchema, `{"n":10}`, `null`, func(r *mcp.CallToolRequest) { r.Params.RawArguments = json.RawMessage(`{"n":1e999}`) }},
	} {
		for _, kind := range []struct {
			name               string
			taskTool, onDemand bool
		}{{"task", false, false}, {"taskOnDemand", false, true}, {"taskTool", true, false}} {
			if leg.name == "argumentsCleared" && kind.onDemand {
				continue // the bytes bind, as the getters read them
			}
			t.Run(leg.name+"/"+kind.name, func(t *testing.T) {
				srv, ran, _ := taskChainServer(leg.schema, kind.taskTool, kind.onDemand, false, leg.hook, ownDecodeRestored(leg.own))
				text, isError := hookAnswer(t, hookCall(t, srv, leg.sent, true))
				assert.True(t, isError, text)
				assert.Contains(t, text, "/n: maximum: got ")
				assert.Zero(t, ran.Load(), "the handler bound bytes never judged")
			})
		}
	}
}

// Under the option the input validation handler is asked once for a task
// call its chain hands down unchanged, in a request rebuilt around its own
// bytes and map too, before the task, and again for one
// whose chain hands down a copy of its bytes, which is judged in the chain.
// Mutant it catches: a task's call told unchanged by its bytes' content.
func TestInputValidationInsideMiddlewareTaskAsks(t *testing.T) {
	for _, leg := range []struct {
		name  string
		pass  func(mcp.CallToolRequest) mcp.CallToolRequest
		asked int32
	}{
		{"unchanged", func(r mcp.CallToolRequest) mcp.CallToolRequest { return r }, 1},
		{"rebuiltAroundOwn", func(r mcp.CallToolRequest) mcp.CallToolRequest {
			return mcp.CallToolRequest{Params: mcp.CallToolParams{Name: r.Params.Name, Task: r.Params.Task, RawArguments: r.Params.RawArguments, Arguments: r.Params.Arguments}}
		}, 1},
		{"copy", func(r mcp.CallToolRequest) mcp.CallToolRequest {
			r.Params.RawArguments = bytes.Clone(r.Params.RawArguments)
			return r
		}, 2},
	} {
		for _, taskTool := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/taskTool=%v", leg.name, taskTool), func(t *testing.T) {
				srv, ran, asked := taskChainServer(hookSchema, taskTool, false, true, nil, leg.pass)
				text, isError := hookAnswer(t, hookCall(t, srv, `{"n":11}`, true))
				assert.False(t, isError, text)
				assert.Equal(t, int32(1), ran.Load())
				assert.Equal(t, leg.asked, asked.Load())
			})
		}
	}
}

// Under the option a middleware added after a task call was validated, and
// before its task's chain is built, is followed by validation in that chain,
// as one added before the call is. Mutant it catches: no check kept for a
// task call while no middleware is added.
func TestInputValidationInsideMiddlewareTaskMiddlewareAddedLate(t *testing.T) {
	var srv *MCPServer
	var once sync.Once
	taskHooks := &TaskHooks{}
	taskHooks.AddOnTaskCreated(func(context.Context, TaskMetrics) {
		once.Do(func() {
			srv.Use(func(next ToolHandlerFunc) ToolHandlerFunc {
				return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					r.Params.Arguments = map[string]any{"n": 11.0}
					return next(ctx, r)
				}
			})
		})
	})
	srv = NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithTaskCapabilities(true, true, true), WithInputValidationInsideMiddleware(), WithTaskHooks(taskHooks))
	var ran atomic.Int32
	tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(hookSchema))
	tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
	srv.AddTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ran.Add(1)
		return mcp.NewToolResultText("ran"), nil
	})
	text, isError := hookAnswer(t, hookCall(t, srv, `{"n":10}`, true))
	assert.True(t, isError, text)
	assert.Equal(t, "input schema validation failed: /n: maximum: got 11, want 10", text)
	assert.Zero(t, ran.Load())
}

// Under the option a request a middleware builds around bytes alone, valid
// ones, reads no map: the getters read none, judged as an empty object, so a
// member the schema requires is refused though the bytes hold it, as before
// the option judged such a request. Mutant it catches: the map beside bytes
// left unjudged when the request holds none.
func TestInputValidationInsideMiddlewareBuiltAroundBytesAlone(t *testing.T) {
	srv, ran, _ := taskChainServer(hookSchema, false, false, false, nil, func(r mcp.CallToolRequest) mcp.CallToolRequest {
		return mcp.CallToolRequest{Params: mcp.CallToolParams{Name: r.Params.Name, RawArguments: json.RawMessage(`{"n":9}`)}}
	})
	text, isError := hookAnswer(t, hookCall(t, srv, `{"n":10}`, false))
	assert.True(t, isError, text)
	assert.Equal(t, "input schema validation failed: <root>: missing property 'n'", text)
	assert.Zero(t, ran.Load())
}
