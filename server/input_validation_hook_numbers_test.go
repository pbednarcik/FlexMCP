package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// hookedIntegerTool is "t", whose id the schema types as integer under
// keyword, bound into an int64 by its typed handler, which answers what it
// bound.
func hookedIntegerTool(keyword string, onDemand bool) ServerTool {
	tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer",`+keyword+`}}}`))
	tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
	return ServerTool{
		Tool: tool,
		Handler: mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a struct {
			ID int64 `json:"id"`
		}) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(fmt.Sprint(a.ID)), nil
		}),
		ArgumentsOnDemand: onDemand,
	}
}

// beforeHooks are the kinds of hook that run before a tools/call with the
// request in hand, as addBeforeHook registers them.
var beforeHooks = []string{"before-call", "before-any"}

// addBeforeHook registers f on hooks as a before-call hook, or, with kind
// "before-any", as a before-any hook that hands it each tools/call request.
func addBeforeHook(hooks *Hooks, kind string, f func(context.Context, any, *mcp.CallToolRequest)) {
	if kind == "before-any" {
		hooks.AddBeforeAny(func(ctx context.Context, id any, _ mcp.MCPMethod, message any) {
			if r, ok := message.(*mcp.CallToolRequest); ok {
				f(ctx, id, r)
			}
		})
		return
	}
	hooks.AddBeforeCallTool(f)
}

// A registered before-call or before-any hook leaves the arguments it does
// not change judged as written, as a call no hook saw: the client's bytes, a
// no-op hook registered, and bytes a hook copied over them or set in their
// place. Past 2^53 an integer and its float64 differ, so 9007199254740993 is
// refused by a maximum of 2^53, a multipleOf 2, a const or an enum of 2^53,
// though its float64 is 2^53, and 9007199254740995 passes a maximum, a const
// or an enum of itself and a multipleOf 5, though its float64 is
// 9007199254740996; each passing call binds the literal whole. Validation
// before the middleware chain and inside it, at once and on demand,
// synchronous and as a task. Mutant it catches: the arguments judged as a
// round trip of the map under a hook, before the chain or inside it (the
// bypass binds 9007199254740993, the equal bounds are refused), or under a
// before-any hook alone.
func TestInputValidationUnderAHookJudgesIntegersAsWritten(t *testing.T) {
	const refused = "refused: input schema validation failed: /id: "
	legs := []struct {
		keyword, id, want string
	}{
		{`"maximum":9007199254740992`, "9007199254740993", refused + "maximum"},
		{`"maximum":9007199254740995`, "9007199254740995", "9007199254740995"},
		{`"multipleOf":2`, "9007199254740993", refused + "multipleOf"},
		{`"multipleOf":5`, "9007199254740995", "9007199254740995"},
		{`"const":9007199254740992`, "9007199254740993", refused + "value must be 9007199254740992"},
		{`"const":9007199254740995`, "9007199254740995", "9007199254740995"},
		{`"enum":[9007199254740992]`, "9007199254740993", refused + "value must be 9007199254740992"},
		{`"enum":[9007199254740995]`, "9007199254740995", "9007199254740995"},
	}
	for _, l := range legs {
		arguments := `{"id":` + l.id + `}`
		// The client's bytes a hook copies arguments over: as long, so that
		// they fit, and passing every leg's schema.
		padded := `{"id":1` + strings.Repeat(" ", len(arguments)-len(`{"id":1}`)) + `}`
		for _, hook := range []string{"none", "no-op", "copies", "replaces"} {
			kinds := beforeHooks
			if hook == "none" {
				kinds = []string{""}
			}
			for _, kind := range kinds {
				for _, inChain := range []bool{false, true} {
					for _, onDemand := range []bool{false, true} {
						for _, task := range []bool{false, true} {
							t.Run(fmt.Sprintf("%s/%s/hook=%s/inChain=%v/onDemand=%v/task=%v", l.keyword, l.id, strings.TrimSuffix(hook+","+kind, ","), inChain, onDemand, task), func(t *testing.T) {
								options := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true)}
								if inChain {
									options = append(options, WithInputValidationInsideMiddleware())
								} else {
									options = append(options, WithInputSchemaValidation())
								}
								sent := arguments
								if hook != "none" {
									hooks := &Hooks{}
									addBeforeHook(hooks, kind, func(_ context.Context, _ any, r *mcp.CallToolRequest) {
										switch hook {
										case "copies":
											copy(r.Params.RawArguments, arguments)
										case "replaces":
											r.Params.RawArguments = json.RawMessage(arguments)
										}
									})
									options = append(options, WithHooks(hooks))
									if hook != "no-op" {
										sent = padded
									}
								}
								srv := NewMCPServer("test", "1.0.0", options...)
								srv.AddTools(hookedIntegerTool(l.keyword, onDemand))
								got := bindCall(t, srv, sent, task)
								if strings.HasPrefix(l.want, refused) {
									assert.True(t, strings.HasPrefix(got, l.want), "id %s under %s ran or was refused for another reason: %s", l.id, l.keyword, got)
									return
								}
								assert.Equal(t, l.want, got)
							})
						}
					}
				}
			}
		}
	}
}

// A before-call hook that changes the map has the map judged and bound, read
// as a round trip, so RequireWholeInt stays strict there: the client sent
// 1e0, which its bytes would pass, and the hook set id to 2^53+4, which a
// maximum of 2^53+2 refuses, or to 2^53+2, which passes and reads as
// inexact, since validation judged a float64 that stands for several
// literals. Before the chain and inside it, at once and on demand,
// synchronous and as a task. Mutants it catches: the bytes judged under a
// hook whatever became of the map (2^53+4 runs); the call left unmarked
// (2^53+2 reads as 9007199254740994).
func TestInputValidationUnderAHookJudgesTheMapItChanged(t *testing.T) {
	for _, id := range []float64{1<<53 + 4, 1<<53 + 2} {
		for _, inChain := range []bool{false, true} {
			for _, onDemand := range []bool{false, true} {
				for _, task := range []bool{false, true} {
					t.Run(fmt.Sprintf("id=%.0f/inChain=%v/onDemand=%v/task=%v", id, inChain, onDemand, task), func(t *testing.T) {
						hooks := &Hooks{}
						hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) {
							r.Params.Arguments = map[string]any{"id": id}
						})
						options := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true), WithHooks(hooks)}
						if inChain {
							options = append(options, WithInputValidationInsideMiddleware())
						} else {
							options = append(options, WithInputSchemaValidation())
						}
						srv := NewMCPServer("test", "1.0.0", options...)
						tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer","maximum":9007199254740994}}}`))
						tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
						srv.AddTools(ServerTool{
							Tool: tool,
							Handler: func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
								n, err := r.RequireWholeInt("id")
								return mcp.NewToolResultText(fmt.Sprintf("%d inexact=%v", n, errors.Is(err, mcp.ErrArgumentInexact))), nil
							},
							ArgumentsOnDemand: onDemand,
						})
						got := bindCall(t, srv, `{"id":1e0}`, task)
						if id > 1<<53+2 {
							assert.True(t, strings.HasPrefix(got, "refused: input schema validation failed: /id: maximum"), "the hook's id ran: %s", got)
							return
						}
						assert.Equal(t, "0 inexact=true", got)
					})
				}
			}
		}
	}
}

// A before-call or before-any hook that leaves the arguments as sent costs
// their validation nothing: the call allocates no more than with no hook, at
// once and on demand, bench/compare's complex call typed. MEASURED with
// testing.AllocsPerRun, at once / on demand: no hook 1056 / 1057, a no-op
// hook 1056 / 1057 (1311 / 1312 when the arguments were judged as a round
// trip).
// Mutant it catches: the arguments judged as a round trip of the map under a
// hook that changed nothing.
func TestInputValidationUnderANoOpHookAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	msg := json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":` + string(complexArguments()) + `}}`)
	measure := func(hook string, onDemand bool) float64 {
		options := []ServerOption{WithToolCapabilities(false), WithInputSchemaValidation()}
		if hook != "" {
			hooks := &Hooks{}
			addBeforeHook(hooks, hook, func(context.Context, any, *mcp.CallToolRequest) {})
			options = append(options, WithHooks(hooks))
		}
		srv := NewMCPServer("test", "1.0.0", options...)
		srv.AddTools(ServerTool{
			Tool: mcp.NewToolWithRawSchema("echo", "", complexRawSchema()),
			Handler: mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a complexTypedArgs) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText(a.Region), nil
			}),
			ArgumentsOnDemand: onDemand,
		})
		out, err := json.Marshal(srv.HandleMessage(t.Context(), msg))
		require.NoError(t, err)
		require.Contains(t, string(out), `"text":"us-east-1"`)
		return testing.AllocsPerRun(200, func() { srv.HandleMessage(t.Context(), msg) })
	}
	for _, onDemand := range []bool{false, true} {
		none := measure("", onDemand)
		for _, kind := range beforeHooks {
			hooked := measure(kind, onDemand)
			t.Logf("allocations per validated typed tools/call, onDemand=%v: no hook %v, a no-op %s hook %v", onDemand, none, kind, hooked)
			assert.LessOrEqual(t, hooked, none, "allocations per validated typed tools/call under a no-op %s hook, onDemand=%v", kind, onDemand)
		}
	}
}

// Under a before-call or before-any hook that changed nothing,
// RequireWholeInt reads the literal validation judged, as with no hook:
// 9007199254740993 under a schema that bounds it at 9007199254740993, not the
// inexact float64 a round trip would have judged. Before the chain and
// inside it, at once and on demand, synchronous and as a task. Mutant it
// catches: the call marked as a round trip under any hook, on either path or
// inside the chain (inexact).
func TestRequireWholeIntUnderANoOpHookReadsTheLiteral(t *testing.T) {
	for _, kind := range beforeHooks {
		for _, inChain := range []bool{false, true} {
			for _, onDemand := range []bool{false, true} {
				for _, task := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/inChain=%v/onDemand=%v/task=%v", kind, inChain, onDemand, task), func(t *testing.T) {
						hooks := &Hooks{}
						addBeforeHook(hooks, kind, func(context.Context, any, *mcp.CallToolRequest) {})
						options := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true), WithHooks(hooks)}
						if inChain {
							options = append(options, WithInputValidationInsideMiddleware())
						} else {
							options = append(options, WithInputSchemaValidation())
						}
						srv := NewMCPServer("test", "1.0.0", options...)
						tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer","maximum":9007199254740993}}}`))
						tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
						srv.AddTools(ServerTool{
							Tool: tool,
							Handler: func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
								n, err := r.RequireWholeInt("id")
								return mcp.NewToolResultText(fmt.Sprintf("%d inexact=%v", n, errors.Is(err, mcp.ErrArgumentInexact))), nil
							},
							ArgumentsOnDemand: onDemand,
						})
						assert.Equal(t, "9007199254740993 inexact=false", bindCall(t, srv, `{"id":9007199254740993}`, task))
					})
				}
			}
		}
	}
}

// Inside the chain, a middleware that hands down a new map holding what was
// sent, a defensive copy, leaves the bytes the ones bound, so they are judged
// as written: 9007199254740993 is refused by a maximum of 2^53, with no hook
// and under a no-op hook, at once and on demand. A copy that differs is
// still judged as encoded again, as it binds: id 2^53+4 set in the copy is
// refused by a maximum of 2^53+2, which the client's literal passes. Mutants
// it catches: the round trip kept for a new map that holds the bytes (the
// copy binds 9007199254740993); the bytes judged whenever the map is new
// (the changed copy binds 9007199254740996).
func TestInputValidationInsideMiddlewareJudgesACopyAsWritten(t *testing.T) {
	for _, changed := range []bool{false, true} {
		for _, hook := range []bool{false, true} {
			for _, onDemand := range []bool{false, true} {
				t.Run(fmt.Sprintf("changed=%v/hook=%v/onDemand=%v", changed, hook, onDemand), func(t *testing.T) {
					options := []ServerOption{WithToolCapabilities(false), WithInputValidationInsideMiddleware(),
						WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
							return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
								copied := maps.Clone(r.GetArguments())
								if changed {
									copied["id"] = float64(1<<53 + 4)
								}
								r.Params.Arguments = copied
								return next(ctx, r)
							}
						})}
					if hook {
						hooks := &Hooks{}
						hooks.AddBeforeCallTool(func(context.Context, any, *mcp.CallToolRequest) {})
						options = append(options, WithHooks(hooks))
					}
					srv := NewMCPServer("test", "1.0.0", options...)
					maximum := `"maximum":9007199254740992`
					if changed {
						maximum = `"maximum":9007199254740994`
					}
					srv.AddTools(hookedIntegerTool(maximum, onDemand))
					got := bindCall(t, srv, `{"id":9007199254740993}`, false)
					assert.True(t, strings.HasPrefix(got, "refused: input schema validation failed: /id: maximum"), "a copy bound past the maximum: %s", got)
				})
			}
		}
	}
}

// A hook's null, spelled with whitespace as json.Encoder writes it, reads as
// null does: the arguments are validated as an empty object and the call runs
// with none, synchronous and as a task, at once and on demand, before the
// chain and inside it. Mutant it catches: null told by its exact bytes alone
// (refused, got null, want object).
func TestInputValidationUnderAHookReadsSpacedNullAsNull(t *testing.T) {
	for _, null := range []string{" null", "null\n"} {
		for _, inChain := range []bool{false, true} {
			for _, onDemand := range []bool{false, true} {
				for _, task := range []bool{false, true} {
					t.Run(fmt.Sprintf("%q/inChain=%v/onDemand=%v/task=%v", null, inChain, onDemand, task), func(t *testing.T) {
						hooks := &Hooks{}
						hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) {
							r.Params.RawArguments = json.RawMessage(null)
						})
						options := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true), WithHooks(hooks)}
						if inChain {
							options = append(options, WithInputValidationInsideMiddleware())
						} else {
							options = append(options, WithInputSchemaValidation())
						}
						srv := NewMCPServer("test", "1.0.0", options...)
						srv.AddTools(hookedIntegerTool(`"maximum":1`, onDemand))
						assert.Equal(t, "0", bindCall(t, srv, `{"id":1}`, task))
					})
				}
			}
		}
	}
}

// A hook that leaves null for the bytes beside a map of its own has the map
// judged and bound, and the call is not marked as a round trip, however null
// is spelled: no literal stands behind the map's float64, so RequireWholeInt
// reads 2^53+2 as it is. Mutant it catches: the mark told null by its exact
// bytes alone (inexact for ` null` and `null\n`).
func TestRequireWholeIntUnderAHookNullBesideAMap(t *testing.T) {
	for _, null := range []string{"null", " null", "null\n"} {
		for _, task := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q/task=%v", null, task), func(t *testing.T) {
				hooks := &Hooks{}
				hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) {
					r.Params.RawArguments = json.RawMessage(null)
					r.Params.Arguments = map[string]any{"id": float64(1<<53 + 2)}
				})
				srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithTaskCapabilities(true, true, true), WithHooks(hooks), WithInputSchemaValidation())
				tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer","maximum":9007199254740994}}}`))
				tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
				srv.AddTools(ServerTool{
					Tool: tool,
					Handler: func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						n, err := r.RequireWholeInt("id")
						return mcp.NewToolResultText(fmt.Sprintf("%d inexact=%v", n, errors.Is(err, mcp.ErrArgumentInexact))), nil
					},
				})
				assert.Equal(t, "9007199254740994 inexact=false", bindCall(t, srv, `{"id":1}`, task))
			})
		}
	}
}
