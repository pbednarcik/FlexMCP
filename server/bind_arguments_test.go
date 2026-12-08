package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// bindArgs is what bindTool's typed handler binds.
type bindArgs struct {
	User  string `json:"user"`
	Count int64  `json:"count"`
}

// bindSchema admits user alice alone and a count of at most 1.
const bindSchema = `{"type":"object","properties":{"user":{"enum":["alice"]},"count":{"type":"integer","maximum":1}}}`

// bindTool is "t", with bindSchema and a typed handler that answers what it
// bound as user/count; task augmentation optional.
func bindTool(onDemand bool) ServerTool {
	tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(bindSchema))
	tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
	return ServerTool{
		Tool: tool,
		Handler: mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a bindArgs) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(fmt.Sprintf("%s/%d", a.User, a.Count)), nil
		}),
		ArgumentsOnDemand: onDemand,
	}
}

// bindCall calls "t" with arguments, as a legacy task when task is set, and
// returns what the handler bound, or "refused: " and the refusal.
func bindCall(t *testing.T, srv *MCPServer, arguments string, task bool) string {
	t.Helper()
	out, err := callForAnswer(t.Context(), srv, arguments, task)
	require.NoError(t, err)
	text, isError, err := toolAnswer(out)
	require.NoError(t, err, out)
	if isError {
		return "refused: " + text
	}
	return text
}

// rewriteToAlice sets the call's arguments to alice/1: a new map, or the
// getters' map changed in place.
func rewriteToAlice(r *mcp.CallToolRequest, inPlace bool) {
	if !inPlace {
		r.Params.Arguments = map[string]any{"user": "alice", "count": float64(1)}
		return
	}
	m := r.GetArguments()
	m["user"] = "alice"
	m["count"] = float64(1)
}

// A typed handler binds what a before-call hook left, a new map or the map
// changed in place, with validation on, where validation judged it, and off,
// where the getters read it. Mutants it catches: BindArguments always reads
// RawArguments; the comparison skipped for the getters' map of a tool that
// reads its arguments on demand.
func TestBindArgumentsFollowsBeforeHookRewrite(t *testing.T) {
	for _, validate := range []bool{false, true} {
		for _, inPlace := range []bool{false, true} {
			for _, onDemand := range []bool{false, true} {
				t.Run(fmt.Sprintf("validate=%v/inPlace=%v/onDemand=%v", validate, inPlace, onDemand), func(t *testing.T) {
					hooks := &Hooks{}
					hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { rewriteToAlice(r, inPlace) })
					opts := []ServerOption{WithToolCapabilities(false), WithHooks(hooks)}
					if validate {
						opts = append(opts, WithInputSchemaValidation())
					}
					srv := NewMCPServer("test", "1.0.0", opts...)
					srv.AddTools(bindTool(onDemand))
					assert.Equal(t, "alice/1", bindCall(t, srv, `{"user":"mallory","count":1000}`, false))
				})
			}
		}
	}
}

// A typed handler binds what a tool middleware left, with validation off,
// before the middleware, where the client's mallory is refused, and inside
// it. Inside, a change made in place with a number sent inexact has the
// client's bytes validated, as documented, and is refused. Mutant it catches:
// BindArguments always reads RawArguments (the inside in-place exact leg
// among them).
func TestBindArgumentsFollowsMiddlewareRewrite(t *testing.T) {
	for _, placement := range []string{"off", "before", "inside"} {
		for _, inPlace := range []bool{false, true} {
			for _, sent := range []string{`{"user":"mallory","count":1000}`, `{"user":"mallory","count":1000e0}`} {
				t.Run(fmt.Sprintf("%s/inPlace=%v/%s", placement, inPlace, sent), func(t *testing.T) {
					opts := []ServerOption{WithToolCapabilities(false), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
						return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							rewriteToAlice(&r, inPlace)
							return next(ctx, r)
						}
					})}
					switch placement {
					case "before":
						opts = append(opts, WithInputSchemaValidation())
					case "inside":
						opts = append(opts, WithInputValidationInsideMiddleware())
					}
					srv := NewMCPServer("test", "1.0.0", opts...)
					srv.AddTools(bindTool(false))
					got := bindCall(t, srv, sent, false)
					if placement == "before" || placement == "inside" && inPlace && sent != `{"user":"mallory","count":1000}` {
						assert.Contains(t, got, "refused: ")
						return
					}
					assert.Equal(t, "alice/1", got)
				})
			}
		}
	}
}

// A middleware added by Use after the server was made is one whose change a
// typed handler binds. Mutant it catches: Use left out of what marks a call
// as one a middleware sees.
func TestBindArgumentsMiddlewareAddedByUse(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false))
	srv.AddTools(bindTool(false))
	srv.Use(func(next ToolHandlerFunc) ToolHandlerFunc {
		return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			rewriteToAlice(&r, true)
			return next(ctx, r)
		}
	})
	assert.Equal(t, "alice/1", bindCall(t, srv, `{"user":"mallory","count":1000}`, false))
}

// When a middleware hands down a new map and new bytes that disagree, the map
// wins: it is what the getters read and what validation judged. Mutants it
// catches: the middleware not counted, and BindArguments always reading
// RawArguments (bob/5). The map compared against the current RawArguments is
// caught by TestInputValidationInsideMiddlewareRawReplacement.
func TestBindArgumentsMapWinsWhenBothMoved(t *testing.T) {
	for _, inside := range []bool{false, true} {
		t.Run(fmt.Sprintf("inside=%v", inside), func(t *testing.T) {
			opts := []ServerOption{WithToolCapabilities(false), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
				return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					r.Params.Arguments = map[string]any{"user": "alice", "count": float64(1)}
					r.Params.RawArguments = json.RawMessage(`{"user":"bob","count":5}`)
					return next(ctx, r)
				}
			})}
			if inside {
				opts = append(opts, WithInputValidationInsideMiddleware())
			}
			srv := NewMCPServer("test", "1.0.0", opts...)
			srv.AddTools(bindTool(false))
			assert.Equal(t, "alice/1", bindCall(t, srv, `{"user":"mallory","count":1000}`, false))
		})
	}
}

// A call no hook or middleware changed binds the client's bytes, a number
// past 2^53 exact, behind a hook that reads and a middleware that passes the
// call on, validation on or off. Mutant it catches: a call a hook or
// middleware sees bound from its map without the comparison (…992).
func TestBindArgumentsUnchangedKeepsExactNumbers(t *testing.T) {
	for _, validate := range []bool{false, true} {
		for _, onDemand := range []bool{false, true} {
			t.Run(fmt.Sprintf("validate=%v/onDemand=%v", validate, onDemand), func(t *testing.T) {
				hooks := &Hooks{}
				hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { _ = r.GetString("user", "") })
				opts := []ServerOption{WithToolCapabilities(false), WithHooks(hooks),
					WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc { return next })}
				if validate {
					opts = append(opts, WithInputSchemaValidation())
				}
				srv := NewMCPServer("test", "1.0.0", opts...)
				tool := bindTool(onDemand)
				tool.Tool = mcp.NewToolWithRawSchema("t", "", json.RawMessage(`{"type":"object"}`))
				srv.AddTools(tool)
				assert.Equal(t, "alice/9007199254740993", bindCall(t, srv, `{"user":"alice","count":9007199254740993}`, false))
			})
		}
	}
}

// A task-augmented call binds what a before-call hook left too, its handler
// on the task's goroutine. Mutant it catches: the call marked as seen on the
// synchronous path alone.
func TestBindArgumentsTaskPathFollowsHook(t *testing.T) {
	for _, validate := range []bool{false, true} {
		t.Run(fmt.Sprintf("validate=%v", validate), func(t *testing.T) {
			hooks := &Hooks{}
			hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { rewriteToAlice(r, true) })
			opts := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true), WithHooks(hooks)}
			if validate {
				opts = append(opts, WithInputSchemaValidation())
			}
			srv := NewMCPServer("test", "1.0.0", opts...)
			srv.AddTools(bindTool(false))
			assert.Equal(t, "alice/1", bindCall(t, srv, `{"user":"mallory","count":1000}`, true))
		})
	}
}

// A before-call hook that sets Arguments to nil leaves the call of a tool
// that reads its arguments at once with none, so its handler binds the zero
// value, which validation judged as {}; for a tool that reads them on demand
// nil means as sent. Mutant it catches: nil taken as unchanged for a tool
// that reads them at once (mallory/1000).
func TestBindArgumentsHookSetsNil(t *testing.T) {
	for _, validate := range []bool{false, true} {
		for _, onDemand := range []bool{false, true} {
			t.Run(fmt.Sprintf("validate=%v/onDemand=%v", validate, onDemand), func(t *testing.T) {
				hooks := &Hooks{}
				hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { r.Params.Arguments = nil })
				opts := []ServerOption{WithToolCapabilities(false), WithHooks(hooks)}
				if validate {
					opts = append(opts, WithInputSchemaValidation())
				}
				srv := NewMCPServer("test", "1.0.0", opts...)
				srv.AddTools(bindTool(onDemand))
				got := bindCall(t, srv, `{"user":"mallory","count":1000}`, false)
				switch {
				case !onDemand:
					assert.Equal(t, "/0", got)
				case validate:
					assert.Contains(t, got, "refused: ")
				default:
					assert.Equal(t, "mallory/1000", got)
				}
			})
		}
	}
}

// A typed call no hook or middleware can see allocates no more than one that
// binds the bytes sent itself. Mutant it catches: a decode run on such a call,
// to compare against or to look for repeated names. The comparison itself
// allocates nothing, so running it here is not caught: the timed benchmark
// owns that cost.
func TestBindArgumentsUnexposedAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	measure := func(handler ToolHandlerFunc) float64 {
		srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false))
		srv.AddTool(mcp.NewToolWithRawSchema("echo", "", complexRawSchema()), handler)
		msg := json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":` + string(complexArguments()) + `}}`)
		out, err := json.Marshal(srv.HandleMessage(t.Context(), msg))
		require.NoError(t, err)
		require.Contains(t, string(out), `"text":"us-east-1"`)
		return testing.AllocsPerRun(500, func() { srv.HandleMessage(t.Context(), msg) })
	}
	typed := measure(mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a complexTypedArgs) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(a.Region), nil
	}))
	direct := measure(func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var a complexTypedArgs
		if err := json.Unmarshal(r.Params.RawArguments, &a); err != nil {
			return nil, err
		}
		return mcp.NewToolResultText(a.Region), nil
	})
	assert.LessOrEqual(t, typed, direct, "allocations per unexposed typed tools/call, against one that binds the bytes sent itself")
}

// A middleware that hands down a request it built, with a new map, has that
// map bound behind validation inside the chain, which judged it, whether it
// copied the bytes sent or not. Mutant it catches: the request a middleware
// built left unmarked (mallory/1000).
func TestBindArgumentsMiddlewareBuildsTheRequest(t *testing.T) {
	for _, keepRaw := range []bool{false, true} {
		for _, onDemand := range []bool{false, true} {
			t.Run(fmt.Sprintf("keepRaw=%v/onDemand=%v", keepRaw, onDemand), func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputValidationInsideMiddleware(),
					WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
						return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							built := mcp.CallToolRequest{Request: r.Request, Header: r.Header}
							built.Params.Name = r.Params.Name
							built.Params.Meta = r.Params.Meta
							if keepRaw {
								built.Params.RawArguments = r.Params.RawArguments
							}
							built.Params.Arguments = map[string]any{"user": "alice", "count": float64(1)}
							return next(ctx, built)
						}
					}))
				srv.AddTools(bindTool(onDemand))
				assert.Equal(t, "alice/1", bindCall(t, srv, `{"user":"mallory","count":1000}`, false))
			})
		}
	}
}

// builtRequest returns the request a middleware builds field by field from r,
// the call it was handed, with the bytes sent copied and, as its Arguments:
// the getters' map ("getters"), r's own ("handed"), a new map holding user
// and count ("new"), or none ("left out").
func builtRequest(r mcp.CallToolRequest, arguments, user string, count float64) mcp.CallToolRequest {
	built := mcp.CallToolRequest{Request: r.Request, Header: r.Header}
	built.Params.Name = r.Params.Name
	built.Params.Meta = r.Params.Meta
	built.Params.Task = r.Params.Task
	built.Params.RawArguments = r.Params.RawArguments
	switch arguments {
	case "getters":
		built.Params.Arguments = r.GetArguments()
	case "handed":
		built.Params.Arguments = r.Params.Arguments
	case "new":
		built.Params.Arguments = map[string]any{"user": user, "count": count}
	}
	return built
}

// A middleware that changes the decoded map in place, or makes a new one, and
// hands down a request it built field by field, the bytes sent copied, has
// what it left bound, wherever validation runs: inside the chain, which
// judged the change, before the chain, which judged what the client sent, or
// not at all. A request built without Arguments reads as the call's own.
// Mutants it catches: a request a middleware built left unmarked, in a chain
// with validation inside or without; its Arguments or its getters' map not
// given back (mallory/1000, alice/1 for zed/7).
func TestBindArgumentsMiddlewareBuildsTheRequestInPlace(t *testing.T) {
	for _, placement := range []struct {
		name       string
		option     ServerOption
		sent, user string
		count      float64
		want       string
	}{
		{"inside", WithInputValidationInsideMiddleware(), `{"user":"mallory","count":1000}`, "alice", 1, "alice/1"},
		{"off", nil, `{"user":"mallory","count":1000}`, "alice", 1, "alice/1"},
		{"before", WithInputSchemaValidation(), `{"user":"alice","count":1}`, "zed", 7, "zed/7"},
	} {
		for _, onDemand := range []bool{false, true} {
			for _, arguments := range []string{"getters", "handed", "left out", "new"} {
				t.Run(fmt.Sprintf("%s/onDemand=%v/%s", placement.name, onDemand, arguments), func(t *testing.T) {
					opts := []ServerOption{WithToolCapabilities(false), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
						return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							if arguments != "new" {
								m := r.GetArguments()
								m["user"] = placement.user
								m["count"] = placement.count
							}
							return next(ctx, builtRequest(r, arguments, placement.user, placement.count))
						}
					})}
					if placement.option != nil {
						opts = append(opts, placement.option)
					}
					srv := NewMCPServer("test", "1.0.0", opts...)
					srv.AddTools(bindTool(onDemand))
					assert.Equal(t, placement.want, bindCall(t, srv, placement.sent, false))
				})
			}
		}
	}
}

// What a middleware hands down is otherwise bound as before: a request it
// built with bytes of its own and no Arguments binds those bytes, whatever it
// did to the call's map; one it decoded itself binds its own bytes, exact;
// the request it was handed, its Arguments set to nil, binds nothing for a
// tool that reads its arguments at once and the bytes sent for one that reads
// them on demand. Mutants it catches: a built request given the call's
// Arguments whatever its bytes; its own sent bytes replaced by the call's; a
// request that kept its mark treated as built.
func TestBindArgumentsMiddlewareHandsDownItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name          string
		hand          func(r mcp.CallToolRequest) mcp.CallToolRequest
		eager, lazily string
	}{
		{"bytes of its own", func(r mcp.CallToolRequest) mcp.CallToolRequest {
			rewriteToAlice(&r, true)
			built := builtRequest(r, "left out", "", 0)
			// As long as the bytes sent, which they are told from by where they are.
			built.Params.RawArguments = json.RawMessage(`{"user":"robert!","count":5555}`)
			return built
		}, "robert!/5555", "robert!/5555"},
		{"decoded again", func(mcp.CallToolRequest) mcp.CallToolRequest {
			var again mcp.CallToolRequest
			if err := json.Unmarshal([]byte(`{"params":{"name":"t","arguments":{"user":"carol","count":9007199254740993}}}`), &again); err != nil {
				panic(err)
			}
			return again
		}, "carol/9007199254740993", "carol/9007199254740993"},
		{"handed, Arguments nil", func(r mcp.CallToolRequest) mcp.CallToolRequest {
			r.Params.Arguments = nil
			return r
		}, "/0", "mallory/1000"},
	} {
		for _, onDemand := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/onDemand=%v", tc.name, onDemand), func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
					return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return next(ctx, tc.hand(r))
					}
				}))
				srv.AddTools(bindTool(onDemand))
				want := tc.eager
				if onDemand {
					want = tc.lazily
				}
				assert.Equal(t, want, bindCall(t, srv, `{"user":"mallory","count":1000}`, false))
			})
		}
	}
}

// A call sent without arguments, in a request a middleware built: nothing is
// bound when it left the Arguments out, and its map when it made one. Mutant
// it catches: the bytes sent read where there are none (a panic).
func TestBindArgumentsMiddlewareBuildsTheRequestOfACallWithoutArguments(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		for arguments, want := range map[string]string{"left out": "/0", "new": "alice/1"} {
			t.Run(fmt.Sprintf("onDemand=%v/%s", onDemand, arguments), func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
					return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return next(ctx, builtRequest(r, arguments, "alice", 1))
					}
				}))
				srv.AddTools(bindTool(onDemand))
				assert.Equal(t, want, bindCall(t, srv, "", false))
			})
		}
	}
}

// A before-call hook that changes the decoded map in place and replaces the
// request with one it built has what it left bound, as a middleware has, with
// validation on, which judged it, and off. Mutant it catches: the request a
// hook built left unmarked (mallory/1000).
func TestBindArgumentsHookBuildsTheRequest(t *testing.T) {
	for _, validate := range []bool{false, true} {
		for _, onDemand := range []bool{false, true} {
			for _, arguments := range []string{"getters", "handed", "left out", "new"} {
				t.Run(fmt.Sprintf("validate=%v/onDemand=%v/%s", validate, onDemand, arguments), func(t *testing.T) {
					hooks := &Hooks{}
					hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) {
						if arguments != "new" {
							rewriteToAlice(r, true)
						}
						*r = builtRequest(*r, arguments, "alice", 1)
					})
					opts := []ServerOption{WithToolCapabilities(false), WithHooks(hooks)}
					if validate {
						opts = append(opts, WithInputSchemaValidation())
					}
					srv := NewMCPServer("test", "1.0.0", opts...)
					srv.AddTools(bindTool(onDemand))
					assert.Equal(t, "alice/1", bindCall(t, srv, `{"user":"mallory","count":1000}`, false))
				})
			}
		}
	}
}

// openBindTool is bindTool with a schema that admits any arguments.
func openBindTool(onDemand bool) ServerTool {
	tool := bindTool(onDemand)
	tool.Tool = mcp.NewToolWithRawSchema("t", "", json.RawMessage(`{"type":"object"}`))
	tool.Tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
	return tool
}

// Bytes a before-call hook, or an outer middleware, set in RawArguments
// alone are bound behind a middleware that hands down a request it built,
// with the Arguments it was handed or none, as behind one that passes the
// request on: also once a getter built the map of a tool that reads its
// arguments on demand, the hook reading it or validation before the chain,
// and on the task path. Mutants it catches: a built request compared against
// the bytes the hook left, not those the decode read (mallory/1000); one
// built around the hook's bytes not given the call's Arguments.
func TestBindArgumentsReplacedBytesBehindABuiltRequest(t *testing.T) {
	replace := func(r *mcp.CallToolRequest) { r.Params.RawArguments = json.RawMessage(`{"user":"alice","count":1}`) }
	for _, by := range []string{"hook", "hook that reads", "hook, validation before", "outer middleware"} {
		for _, hands := range []string{"none", "pass", "handed", "left out"} {
			for _, onDemand := range []bool{false, true} {
				for _, task := range []bool{false, true} {
					if by == "outer middleware" && hands == "none" {
						continue
					}
					t.Run(fmt.Sprintf("%s/%s/onDemand=%v/task=%v", by, hands, onDemand, task), func(t *testing.T) {
						opts := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true)}
						if by == "outer middleware" {
							opts = append(opts, WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
								return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
									replace(&r)
									return next(ctx, r)
								}
							}))
						} else {
							hooks := &Hooks{}
							hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) {
								if by == "hook that reads" {
									r.GetArguments()
								}
								replace(r)
							})
							opts = append(opts, WithHooks(hooks))
						}
						if by == "hook, validation before" {
							opts = append(opts, WithInputSchemaValidation())
						}
						if hands != "none" {
							opts = append(opts, WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
								return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
									if hands == "pass" {
										return next(ctx, r)
									}
									return next(ctx, builtRequest(r, hands, "", 0))
								}
							}))
						}
						srv := NewMCPServer("test", "1.0.0", opts...)
						srv.AddTools(openBindTool(onDemand))
						assert.Equal(t, "alice/1", bindCall(t, srv, `{"user":"mallory","count":1000}`, task))
					})
				}
			}
		}
	}
}

// When a hook set new RawArguments and a middleware then changed the map in
// place, the map is bound, as when both moved in one request, also in a
// request the middleware built around the hook's bytes with no Arguments:
// those bytes are the call's RawArguments by then. Mutant it catches: a
// built request told the call's by the bytes the decode read, not by its
// RawArguments (bob/5).
func TestBindArgumentsMapWinsBehindABuiltRequest(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		for _, arguments := range []string{"getters", "handed", "left out"} {
			t.Run(fmt.Sprintf("onDemand=%v/%s", onDemand, arguments), func(t *testing.T) {
				hooks := &Hooks{}
				hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) {
					r.Params.RawArguments = json.RawMessage(`{"user":"bob","count":5}`)
				})
				srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithHooks(hooks), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
					return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						rewriteToAlice(&r, true)
						return next(ctx, builtRequest(r, arguments, "", 0))
					}
				}))
				srv.AddTools(bindTool(onDemand))
				assert.Equal(t, "alice/1", bindCall(t, srv, `{"user":"mallory","count":1000}`, false))
			})
		}
	}
}

// A middleware that sets new RawArguments and nil Arguments on the request
// it was handed, which keeps the call's mark: a tool that reads its arguments
// at once binds nothing, the nil being the change, and one that reads them
// on demand, where nil means as sent, the new bytes, whether a getter built
// its map or not.
func TestBindArgumentsMiddlewareSetsNilAndNewBytes(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		for _, reads := range []bool{false, true} {
			t.Run(fmt.Sprintf("onDemand=%v/reads=%v", onDemand, reads), func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
					return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						if reads {
							r.GetArguments()
						}
						r.Params.Arguments = nil
						r.Params.RawArguments = json.RawMessage(`{"user":"alice","count":1}`)
						return next(ctx, r)
					}
				}))
				srv.AddTools(bindTool(onDemand))
				want := "/0"
				if onDemand {
					want = "alice/1"
				}
				assert.Equal(t, want, bindCall(t, srv, `{"user":"mallory","count":1000}`, false))
			})
		}
	}
}

// RequireWholeInt stays strict behind a middleware that hands down a request
// it built: a hook put 2^53+2 in the map where the client sent 2^53+1,
// validation judged the map, and the float64 may stand for others, in the
// request the middleware was handed, in one it built with those Arguments or
// none, and in one the hook built. A request the middleware decoded itself
// carries no such mark: its number reads as its own bytes hold it, which
// validation inside the chain judged as written, since its map holds them.
// Mutants it catches: the mark not given to a built request; given to one
// with bytes of its own.
func TestRequireWholeIntBehindABuiltRequest(t *testing.T) {
	const schema = `{"type":"object","properties":{"count":{"type":"integer","maximum":9007199254740994}}}`
	for _, hands := range []string{"none", "pass", "handed", "left out", "the hook builds", "decoded again"} {
		for _, inside := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/inside=%v", hands, inside), func(t *testing.T) {
				hooks := &Hooks{}
				hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) {
					r.Params.Arguments = map[string]any{"count": float64(1<<53 + 2)}
					if hands == "the hook builds" {
						*r = builtRequest(*r, "handed", "", 0)
					}
				})
				opts := []ServerOption{WithToolCapabilities(false), WithHooks(hooks)}
				if inside {
					opts = append(opts, WithInputValidationInsideMiddleware())
				} else {
					opts = append(opts, WithInputSchemaValidation())
				}
				if hands != "none" && hands != "the hook builds" {
					opts = append(opts, WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
						return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							switch hands {
							case "pass":
								return next(ctx, r)
							case "decoded again":
								var again mcp.CallToolRequest
								if err := json.Unmarshal([]byte(`{"params":{"name":"t","arguments":{"count":9007199254740993}}}`), &again); err != nil {
									return nil, err
								}
								return next(ctx, again)
							}
							return next(ctx, builtRequest(r, hands, "", 0))
						}
					}))
				}
				srv := NewMCPServer("test", "1.0.0", opts...)
				srv.AddTool(mcp.NewToolWithRawSchema("t", "", json.RawMessage(schema)), func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					n, err := r.RequireWholeInt("count")
					return mcp.NewToolResultText(fmt.Sprintf("%d inexact=%v", n, errors.Is(err, mcp.ErrArgumentInexact))), nil
				})
				want := "0 inexact=true"
				if hands == "decoded again" {
					// Before the chain validation never judged these bytes; inside
					// it, it judged them as written.
					want = "9007199254740993 inexact=false"
				}
				assert.Equal(t, want, bindCall(t, srv, `{"count":9007199254740993}`, false))
			})
		}
	}
}

// The same on the task path of the 2025-11-25 protocol version: a tool run
// as a task behind a tool middleware, and a task tool behind its own. Mutant
// it catches: the built request marked on the synchronous path only.
func TestBindArgumentsMiddlewareBuildsTheRequestOnTheTaskPath(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		for _, arguments := range []string{"getters", "left out"} {
			t.Run(fmt.Sprintf("tool/onDemand=%v/%s", onDemand, arguments), func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithTaskCapabilities(true, true, true),
					WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
						return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							rewriteToAlice(&r, true)
							return next(ctx, builtRequest(r, arguments, "", 0))
						}
					}))
				srv.AddTools(bindTool(onDemand))
				assert.Equal(t, "alice/1", bindCall(t, srv, `{"user":"mallory","count":1000}`, true))
			})
		}
	}
	for _, arguments := range []string{"getters", "left out"} {
		t.Run("task tool/"+arguments, func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithTaskCapabilities(true, true, true))
			bound := make(chan string, 1)
			tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(bindSchema))
			tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportRequired}
			srv.AddTaskTool(tool, func(_ context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				var a bindArgs
				err := r.BindArguments(&a)
				bound <- fmt.Sprintf("%s/%d %v", a.User, a.Count, err)
				return nil, errors.New("the test ends here")
			})
			srv.UseForTaskTools(func(next TaskToolHandlerFunc) TaskToolHandlerFunc {
				return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
					rewriteToAlice(&r, true)
					return next(ctx, builtRequest(r, arguments, "", 0))
				}
			})
			srv.HandleMessage(t.Context(), json.RawMessage(
				`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":{"user":"mallory","count":1000},"task":{}}}`))
			select {
			case got := <-bound:
				assert.Equal(t, "alice/1 <nil>", got)
			case <-time.After(10 * time.Second):
				t.Fatal("the task tool's handler did not run")
			}
		})
	}
}

// A typed call behind a user's middleware pays one allocation for the link
// that marks a built request, over the same call behind a middleware of the
// server's own, which gets no link. Mutants it catches: the link built for
// every call; a request moved to the heap to be marked.
func TestBindArgumentsMiddlewareLinkAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	pass := func(next ToolHandlerFunc) ToolHandlerFunc { return next }
	measure := func(option ServerOption) float64 {
		srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), option)
		srv.AddTool(mcp.NewToolWithRawSchema("echo", "", complexRawSchema()),
			mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a complexTypedArgs) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText(a.Region), nil
			}))
		msg := json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":` + string(complexArguments()) + `}}`)
		out, err := json.Marshal(srv.HandleMessage(t.Context(), msg))
		require.NoError(t, err)
		require.Contains(t, string(out), `"text":"us-east-1"`)
		return testing.AllocsPerRun(500, func() { srv.HandleMessage(t.Context(), msg) })
	}
	own := measure(func(s *MCPServer) { s.appendToolMiddleware(pass) })
	user := measure(WithToolHandlerMiddleware(pass))
	assert.Equal(t, own+1, user, "allocations per typed tools/call behind a user's middleware, against the server's own") //nolint:testifylint // whole counts
}

// An input validation handler that changes the arguments it is given and
// lets the call run has its change bound, with no hook and under a
// before-call hook that left the arguments as sent, where Effective is the
// call's own map. Under a hook that set a map no longer holding what the
// bytes decode to, Effective is the copy that map was judged as, encoded
// again, so the change is lost and the hook's map is bound (zed/1000).
// Mutants it catches: a server with a validation handler left out of
// callArgumentsSeen (mallory/1000); the arguments judged as a round trip
// under a hook that changed nothing (mallory/1000).
func TestBindArgumentsValidationHandlerChange(t *testing.T) {
	for _, hook := range []string{"none", "no-op", "sets a map"} {
		for _, onDemand := range []bool{false, true} {
			t.Run(fmt.Sprintf("hook=%s/onDemand=%v", hook, onDemand), func(t *testing.T) {
				options := []ServerOption{WithToolCapabilities(false), WithInputSchemaValidation(),
					WithInputValidationHandler(func(_ context.Context, _ mcp.Tool, args CallArguments, _ InputValidationFailure) (*mcp.CallToolResult, bool) {
						args.Effective["user"] = "alice"
						args.Effective["count"] = float64(1)
						return nil, false
					})}
				want := "alice/1"
				if hook != "none" {
					hooks := &Hooks{}
					hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) {
						if hook == "sets a map" {
							r.Params.Arguments = map[string]any{"user": "zed", "count": float64(1000)}
						}
					})
					options = append(options, WithHooks(hooks))
					if hook == "sets a map" {
						want = "zed/1000"
					}
				}
				srv := NewMCPServer("test", "1.0.0", options...)
				srv.AddTools(bindTool(onDemand))
				assert.Equal(t, want, bindCall(t, srv, `{"user":"mallory","count":1000}`, false))
			})
		}
	}
}

// A task tool's middleware added by UseForTaskTools has the arguments it
// left bound by the task tool's handler. Mutant it catches: UseForTaskTools
// not counted (mallory/1000).
func TestBindArgumentsTaskToolMiddleware(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithTaskCapabilities(true, true, true))
	bound := make(chan string, 1)
	tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(bindSchema))
	tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportRequired}
	srv.AddTaskTool(tool, func(_ context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
		var a bindArgs
		err := r.BindArguments(&a)
		bound <- fmt.Sprintf("%s/%d %v", a.User, a.Count, err)
		return nil, errors.New("the test ends here")
	})
	srv.UseForTaskTools(func(next TaskToolHandlerFunc) TaskToolHandlerFunc {
		return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			rewriteToAlice(&r, true)
			return next(ctx, r)
		}
	})
	srv.HandleMessage(t.Context(), json.RawMessage(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":{"user":"mallory","count":1000},"task":{}}}`))
	select {
	case got := <-bound:
		assert.Equal(t, "alice/1 <nil>", got)
	case <-time.After(10 * time.Second):
		t.Fatal("the task tool's handler did not run")
	}
}

// WithRecovery is a middleware of the server's own: it leaves calls
// unmarked, so they bind with no comparison. Mutant it catches: WithRecovery
// counted as a user's middleware.
func TestWithRecoveryLeavesCallsUnmarked(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithRecovery())
	assert.False(t, srv.callArgumentsSeen())
	srv = NewMCPServer("test", "1.0.0", WithRecovery(), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc { return next }))
	assert.True(t, srv.callArgumentsSeen())
}

// A tool's own handler that changes the arguments before it calls a typed
// one is not followed unless it hands down the map with RawArguments nil, as
// BindArguments documents; then the typed handler binds the map, whether or
// not a hook marked the call. Pins the documented contract of the wrapper.
func TestBindArgumentsToolWrapperHandsDownTheMap(t *testing.T) {
	for _, hook := range []bool{false, true} {
		for _, onDemand := range []bool{false, true} {
			t.Run(fmt.Sprintf("hook=%v/onDemand=%v", hook, onDemand), func(t *testing.T) {
				opts := []ServerOption{WithToolCapabilities(false)}
				if hook {
					hooks := &Hooks{}
					hooks.AddBeforeCallTool(func(context.Context, any, *mcp.CallToolRequest) {})
					opts = append(opts, WithHooks(hooks))
				}
				srv := NewMCPServer("test", "1.0.0", opts...)
				tool := bindTool(onDemand)
				typed := tool.Handler
				tool.Handler = func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					m := r.GetArguments()
					m["user"] = "alice"
					m["count"] = float64(1)
					r.Params.Arguments = m
					r.Params.RawArguments = nil
					return typed(ctx, r)
				}
				srv.AddTools(tool)
				assert.Equal(t, "alice/1", bindCall(t, srv, `{"user":"mallory","count":1000}`, false))
			})
		}
	}
}

// Bytes a before-call hook or a middleware rewrote in RawArguments' own
// array, at the same length or shorter onto [:0], are bound as the new bytes
// they are: the bytes the decode read share that array, so they changed too,
// and the map still holds what the client sent. Whether the hook read the
// map first, behind a middleware that passes the request on or hands down
// one it built, at once and on demand, and on the task path. Mutants it
// catches: the sum of the bytes sent not compared, or taken once the hooks
// ran (mallory/1000).
func TestBindArgumentsBytesRewrittenInPlace(t *testing.T) {
	const edited = `{"user":"alice","count":100000}`
	const sent = `{"user":"mallory","count":1000}`
	require.Equal(t, len(sent), len(edited))
	for _, by := range []string{"hook", "hook that reads", "middleware"} {
		for _, how := range []string{"copy", "append"} {
			for _, hands := range []string{"none", "pass", "handed", "left out"} {
				for _, onDemand := range []bool{false, true} {
					for _, task := range []bool{false, true} {
						t.Run(fmt.Sprintf("%s/%s/%s/onDemand=%v/task=%v", by, how, hands, onDemand, task), func(t *testing.T) {
							rewrite := func(r *mcp.CallToolRequest) {
								if by == "hook that reads" {
									r.GetArguments()
								}
								if how == "copy" {
									copy(r.Params.RawArguments, edited)
									return
								}
								r.Params.RawArguments = append(r.Params.RawArguments[:0], `{"user":"alice","count":1}`...)
							}
							opts := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true)}
							if by == "middleware" {
								opts = append(opts, WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
									return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
										rewrite(&r)
										return next(ctx, r)
									}
								}))
							} else {
								hooks := &Hooks{}
								hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { rewrite(r) })
								opts = append(opts, WithHooks(hooks))
							}
							if hands != "none" {
								opts = append(opts, WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
									return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
										if hands == "pass" {
											return next(ctx, r)
										}
										return next(ctx, builtRequest(r, hands, "", 0))
									}
								}))
							}
							srv := NewMCPServer("test", "1.0.0", opts...)
							srv.AddTools(openBindTool(onDemand))
							want := "alice/100000"
							if how == "append" {
								want = "alice/1"
							}
							assert.Equal(t, want, bindCall(t, srv, sent, task))
						})
					}
				}
			}
		}
	}
}

// A request a middleware decoded again and then changed the map of has the
// map bound: its own bytes are what the map is compared against, summed when
// the request reaches the chain's end. Mutant it catches: those bytes left
// without a sum, so that they read as rewritten (bob/2).
func TestBindArgumentsMiddlewareDecodesAgainAndChangesTheMap(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		t.Run(fmt.Sprintf("onDemand=%v", onDemand), func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
				return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					again := mcp.CallToolRequest{Request: r.Request, Header: r.Header}
					require.NoError(t, json.Unmarshal([]byte(`{"name":"t","arguments":{"user":"bob","count":2}}`), &again.Params))
					rewriteToAlice(&again, true)
					return next(ctx, again)
				}
			}))
			srv.AddTools(openBindTool(onDemand))
			assert.Equal(t, "alice/1", bindCall(t, srv, `{"user":"mallory","count":1000}`, false))
		})
	}
}

// A middleware added by Use once a call is decoded, before its chain is
// built, on a server that had no hook or middleware: the call was never
// marked, so the bytes sent were never summed. What the middleware leaves in
// a request it built is bound all the same, the sum taken at the chain's
// end; a tool filter, which runs between the decode and the chain, adds the
// middleware. Mutant it catches: an unmarked call's bytes not summed there,
// so that they read as rewritten (mallory/1000).
func TestBindArgumentsMiddlewareAddedAfterTheDecode(t *testing.T) {
	for _, hands := range []string{"new", "left out", "handed", "pass"} {
		for _, onDemand := range []bool{false, true} {
			for _, task := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/onDemand=%v/task=%v", hands, onDemand, task), func(t *testing.T) {
					var srv *MCPServer
					var added atomic.Bool
					middleware := func(next ToolHandlerFunc) ToolHandlerFunc {
						return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							if hands == "new" {
								return next(ctx, builtRequest(r, "new", "bob", 2))
							}
							m := r.GetArguments()
							m["user"] = "bob"
							m["count"] = float64(2)
							if hands == "pass" {
								return next(ctx, r)
							}
							return next(ctx, builtRequest(r, hands, "", 0))
						}
					}
					srv = NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithTaskCapabilities(true, true, true),
						WithToolFilter(func(_ context.Context, tools []mcp.Tool) []mcp.Tool {
							if added.CompareAndSwap(false, true) {
								srv.Use(middleware)
							}
							return tools
						}))
					srv.AddTools(openBindTool(onDemand))
					assert.Equal(t, "bob/2", bindCall(t, srv, `{"user":"mallory","count":1000}`, task))
					assert.True(t, added.Load())
				})
			}
		}
	}
}

// The limit BindArguments documents: a middleware that decodes a request of
// its own and then writes into those bytes has the map it decoded bound, not
// the bytes it wrote; replacing RawArguments binds the new bytes.
func TestBindArgumentsMiddlewareWritesIntoItsOwnDecode(t *testing.T) {
	for _, replaces := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaces=%v", replaces), func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
				return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					again := mcp.CallToolRequest{Request: r.Request, Header: r.Header}
					require.NoError(t, json.Unmarshal([]byte(`{"name":"t","arguments":{"user":"carol","count":3}}`), &again.Params))
					if replaces {
						again.Params.RawArguments = json.RawMessage(`{"user":"dave1","count":4}`)
					} else {
						copy(again.Params.RawArguments, `{"user":"dave1","count":4}`)
					}
					return next(ctx, again)
				}
			}))
			srv.AddTools(openBindTool(false))
			want := "carol/3"
			if replaces {
				want = "dave1/4"
			}
			assert.Equal(t, want, bindCall(t, srv, `{"user":"mallory","count":1000}`, false))
		})
	}
}
