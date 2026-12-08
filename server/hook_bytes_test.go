package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// hookBytesArgs is what hookBytesTool binds.
type hookBytesArgs struct {
	User  string `json:"user"`
	Count int64  `json:"count"`
}

// hookBytesSchema requires user and admits a count of at most 10;
// hookBytesClient, the arguments every call sends, is valid against it.
const (
	hookBytesSchema = `{"type":"object","properties":{"user":{"type":"string"},"count":{"type":"integer","maximum":10}},"required":["user"]}`
	hookBytesClient = `{"user":"mallory","count":5}`
)

// hookBytes are the bytes a hook leaves, by the count they carry: 99 fails
// hookBytesSchema, 7 passes it. "short" is shorter than hookBytesClient, so
// an append onto RawArguments[:0] writes it into the client's array and
// leaves the rest of that array behind it; "same" is exactly as long, for a
// copy over the client's bytes.
var hookBytes = map[int]map[string]string{
	99: {"short": `{"user":"alice","count":99}`, "same": `{"user":"alice","count": 99}`},
	7:  {"short": `{"user":"alice","count":7}`, "same": `{"user":"alice", "count": 7}`},
}

// hookBytesTool is "t", with hookBytesSchema and a handler that binds the
// arguments, as a typed handler does, then reads them through the getters, as
// an untyped one does, and answers both: "bind=user/count getters=user/count".
func hookBytesTool(onDemand bool) ServerTool {
	tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(hookBytesSchema))
	tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
	return ServerTool{
		Tool: tool,
		Handler: func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var a hookBytesArgs
			bind := "bind-error"
			if r.BindArguments(&a) == nil {
				bind = fmt.Sprintf("%s/%d", a.User, a.Count)
			}
			return mcp.NewToolResultText(fmt.Sprintf("bind=%s getters=%s/%v", bind, r.GetString("user", "-"), r.GetFloat("count", -1))), nil
		},
		ArgumentsOnDemand: onDemand,
	}
}

// hookBytesEdit makes edit on r with the bytes that carry count: new bytes,
// bytes appended onto RawArguments[:0] or copied over them, each also after a
// getter built the map; or bytes copied over them and the map changed in
// place to a valid count 3.
func hookBytesEdit(r *mcp.CallToolRequest, edit string, count int) {
	b := hookBytes[count]
	if rest, read := strings.CutPrefix(edit, "read+"); read {
		_ = r.GetArguments()
		edit = rest
	}
	switch edit {
	case "raw-new":
		r.Params.RawArguments = json.RawMessage(b["short"])
	case "raw-append0":
		r.Params.RawArguments = append(r.Params.RawArguments[:0], b["short"]...)
	case "raw-copy":
		copy(r.Params.RawArguments, b["same"])
	case "copy+map-inplace":
		copy(r.Params.RawArguments, b["same"])
		m := r.GetArguments()
		m["user"] = "alice"
		m["count"] = float64(3)
	default:
		panic(edit)
	}
}

// hookBytesRawEdits are the edits of RawArguments alone.
var hookBytesRawEdits = []string{"raw-new", "raw-append0", "raw-copy", "read+raw-new", "read+raw-append0", "read+raw-copy"}

// hookBytesServer is a server whose hook, as writer names it, runs hook on
// every tools/call: a before-call hook with validation before the middleware
// chain ("hook-before"), inside it ("hook-inside") or off ("hook-off"), or a
// before-any hook with validation before the chain ("anyhook-before").
func hookBytesServer(writer string, hook func(*mcp.CallToolRequest)) *MCPServer {
	return hookBytesServerAfter(writer, hook, nil)
}

// hookBytesServerAfter is hookBytesServer with after, when not nil, run by a
// hook after every tools/call.
func hookBytesServerAfter(writer string, hook, after func(*mcp.CallToolRequest)) *MCPServer {
	opts := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true)}
	switch writer {
	case "hook-inside":
		opts = append(opts, WithInputValidationInsideMiddleware())
	case "hook-before", "anyhook-before":
		opts = append(opts, WithInputSchemaValidation())
	}
	hooks := &Hooks{}
	if writer == "anyhook-before" {
		hooks.AddBeforeAny(func(_ context.Context, _ any, method mcp.MCPMethod, message any) {
			if r, ok := message.(*mcp.CallToolRequest); ok && method == mcp.MethodToolsCall {
				hook(r)
			}
		})
	} else {
		hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { hook(r) })
	}
	if after != nil {
		hooks.AddAfterCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest, _ any) { after(r) })
	}
	return NewMCPServer("test", "1.0.0", append(opts, WithHooks(hooks))...)
}

// hookBytesCall calls hookBytesTool on srv with hookBytesClient, as a legacy
// task when task is set, and returns its answer, or "refused: " and the
// refusal.
func hookBytesCall(t *testing.T, srv *MCPServer, onDemand, task bool) string {
	t.Helper()
	srv.AddTools(hookBytesTool(onDemand))
	return bindCall(t, srv, hookBytesClient, task)
}

// A before-call or before-any hook that leaves RawArguments other than the
// bytes the map was decoded from, the map as the client sent it, has those
// bytes validated: count 99 is refused, wherever validation runs, whether the
// tool reads its arguments at once or on demand, sync or as a task. Mutant it
// catches: only a new slice followed, not bytes rewritten in place.
func TestHookBytesAreValidated(t *testing.T) {
	edits := append(append([]string(nil), hookBytesRawEdits...), "copy+map-inplace")
	for _, writer := range []string{"hook-before", "anyhook-before", "hook-inside"} {
		for _, edit := range edits {
			for _, onDemand := range []bool{false, true} {
				for _, task := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/onDemand=%v/task=%v", writer, edit, onDemand, task), func(t *testing.T) {
						srv := hookBytesServer(writer, func(r *mcp.CallToolRequest) { hookBytesEdit(r, edit, 99) })
						got := hookBytesCall(t, srv, onDemand, task)
						assert.True(t, strings.HasPrefix(got, "refused: "), "count 99 left by the hook ran: %s", got)
					})
				}
			}
		}
	}
}

// Valid bytes a hook leaves are what validation, the getters and the bind all
// read, with validation on or off: the getters no longer read the client's
// map while the bind reads the hook's bytes.
func TestHookBytesReachEveryReader(t *testing.T) {
	for _, writer := range []string{"hook-before", "anyhook-before", "hook-inside", "hook-off"} {
		for _, edit := range hookBytesRawEdits {
			for _, onDemand := range []bool{false, true} {
				for _, task := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/onDemand=%v/task=%v", writer, edit, onDemand, task), func(t *testing.T) {
						srv := hookBytesServer(writer, func(r *mcp.CallToolRequest) { hookBytesEdit(r, edit, 7) })
						assert.Equal(t, "bind=alice/7 getters=alice/7", hookBytesCall(t, srv, onDemand, task))
					})
				}
			}
		}
	}
}

// On demand, valid bytes a hook appends onto RawArguments[:0] before any
// getter ran, shorter than the client's, are read as they stand, not with the
// client's last bytes behind them: the call runs, and the getters and the
// bind both read alice/7.
func TestHookBytesStaleTail(t *testing.T) {
	for _, writer := range []string{"hook-before", "anyhook-before", "hook-inside", "hook-off"} {
		for _, task := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/task=%v", writer, task), func(t *testing.T) {
				srv := hookBytesServer(writer, func(r *mcp.CallToolRequest) { hookBytesEdit(r, "raw-append0", 7) })
				assert.Equal(t, "bind=alice/7 getters=alice/7", hookBytesCall(t, srv, true, task))
			})
		}
	}
}

// A hook that sets new RawArguments and a new map has the map validated,
// read and bound, as BindArguments binds the map when both changed: count 3,
// not the bytes' 99. Mutant it catches: the bytes followed when the map
// changed too.
func TestHookBytesBesideANewMap(t *testing.T) {
	for _, writer := range []string{"hook-before", "anyhook-before", "hook-inside", "hook-off"} {
		for _, onDemand := range []bool{false, true} {
			for _, task := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/onDemand=%v/task=%v", writer, onDemand, task), func(t *testing.T) {
					srv := hookBytesServer(writer, func(r *mcp.CallToolRequest) {
						r.Params.RawArguments = json.RawMessage(hookBytes[99]["short"])
						r.Params.Arguments = map[string]any{"user": "alice", "count": float64(3)}
					})
					assert.Equal(t, "bind=alice/3 getters=alice/3", hookBytesCall(t, srv, onDemand, task))
				})
			}
		}
	}
}

// Bytes a hook leaves that are not JSON, not an object, or hold a number past
// a float64's range leave no arguments: validation refuses them, here for the
// member the schema requires, and nothing of them is read. Mutant it catches:
// the part of a value a failed decode leaves kept (alice/0).
func TestHookBytesInvalid(t *testing.T) {
	for _, bytes := range []string{`{"user":`, `[1,2]`, `{"user":"alice","count":1e999}`} {
		for _, onDemand := range []bool{false, true} {
			for _, task := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/onDemand=%v/task=%v", bytes, onDemand, task), func(t *testing.T) {
					srv := hookBytesServer("hook-before", func(r *mcp.CallToolRequest) { r.Params.RawArguments = json.RawMessage(bytes) })
					got := hookBytesCall(t, srv, onDemand, task)
					assert.True(t, strings.HasPrefix(got, "refused: input schema validation failed"), "bytes %s ran: %s", bytes, got)
				})
			}
		}
	}
}

// A call no hook changed pays nothing for following a hook's bytes: with no
// hook, and with a hook that only reads the arguments. Ceilings measured
// with testing.AllocsPerRun, at once / on demand: no hook 33 / 17, with
// validation 59 / 60; a reading hook with validation 90 / 91;
// a hook that replaced the bytes 50 / 18, with validation 107 / 92. Mutants
// it catches: the bytes decoded again for a call whose hook left them; an
// on-demand call's new bytes decoded at once.
func TestHookBytesAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	const arguments = `{"user":"mallory","count":5,"tags":["a","b","c"],"nested":{"x":1.5,"y":[1,2,3],"z":"zz"}}`
	msg := json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":` + arguments + `}}`)
	replaced := json.RawMessage(`{"user":"alice!!","count":7,"tags":["a","b","c"],"nested":{"x":1.5,"y":[1,2,3],"z":"zz"}}`)
	measure := func(validate bool, hook string, onDemand bool) float64 {
		opts := []ServerOption{WithToolCapabilities(false)}
		if validate {
			opts = append(opts, WithInputSchemaValidation())
		}
		if hook != "" {
			hooks := &Hooks{}
			hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) {
				if hook == "reads" {
					_ = r.GetArguments()
					return
				}
				r.Params.RawArguments = replaced
			})
			opts = append(opts, WithHooks(hooks))
		}
		srv := NewMCPServer("test", "1.0.0", opts...)
		srv.AddTools(ServerTool{
			Tool: mcp.NewToolWithRawSchema("t", "", json.RawMessage(hookBytesSchema)),
			Handler: mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, _ hookBytesArgs) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{}, nil
			}),
			ArgumentsOnDemand: onDemand,
		})
		out, err := json.Marshal(srv.HandleMessage(t.Context(), msg))
		require.NoError(t, err)
		require.Contains(t, string(out), `"result"`)
		require.NotContains(t, string(out), `"isError"`)
		return testing.AllocsPerRun(200, func() { srv.HandleMessage(t.Context(), msg) })
	}
	for _, leg := range []struct {
		name                   string
		validate               bool
		hook                   string
		maxAtOnce, maxOnDemand float64
	}{
		{"no hook", false, "", 33, 17},
		{"no hook, validation", true, "", 59, 60},
		{"reading hook, validation", true, "reads", 90, 91},
		{"replacing hook", false, "replaces", 50, 18},
		{"replacing hook, validation", true, "replaces", 107, 92},
	} {
		atOnce, onDemand := measure(leg.validate, leg.hook, false), measure(leg.validate, leg.hook, true)
		t.Logf("allocations per typed tools/call, %s: %v at once, %v on demand", leg.name, atOnce, onDemand)
		assert.LessOrEqual(t, atOnce, leg.maxAtOnce, "allocations per typed tools/call at once, %s", leg.name)
		assert.LessOrEqual(t, onDemand, leg.maxOnDemand, "allocations per typed tools/call on demand, %s", leg.name)
	}
}

// hookBytesLooseSchema is hookBytesSchema without the required member, so
// that arguments with no user are judged by count alone.
const hookBytesLooseSchema = `{"type":"object","properties":{"user":{"type":"string"},"count":{"type":"integer","maximum":10}}}`

// hookBytesLooseTool is hookBytesTool under hookBytesLooseSchema, its answer
// led by whether the handler saw Params.Arguments nil: "nil=<bool> bind=...".
func hookBytesLooseTool(onDemand bool) ServerTool {
	tool := hookBytesTool(onDemand)
	tool.Tool.RawInputSchema = json.RawMessage(hookBytesLooseSchema)
	handler := tool.Handler
	tool.Handler = func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		result, err := handler(ctx, r)
		if err == nil {
			text := result.Content[0].(mcp.TextContent)
			text.Text = fmt.Sprintf("nil=%v %s", r.Params.Arguments == nil, text.Text)
			result.Content[0] = text
		}
		return result, err
	}
	return tool
}

// hookBytesWriters are the hook placements of hookBytesServer.
var hookBytesWriters = []string{"hook-before", "anyhook-before", "hook-inside", "hook-off"}

// A hook that sets RawArguments on a call whose client sent no arguments has
// them validated, read and bound, as when the client sent some: count 99 is
// refused wherever validation runs, and with it off the getters and the bind
// read alice/99. Beside a new map, the map wins. On demand, the handler still
// sees Params.Arguments nil. Mutant it catches: no sent bytes taken as "the
// bytes are as sent" (alice/99 bound, validation judged {}).
func TestHookBytesWithoutClientArguments(t *testing.T) {
	for _, writer := range hookBytesWriters {
		for _, both := range []bool{false, true} {
			for _, onDemand := range []bool{false, true} {
				for _, task := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/map=%v/onDemand=%v/task=%v", writer, both, onDemand, task), func(t *testing.T) {
						srv := hookBytesServer(writer, func(r *mcp.CallToolRequest) {
							r.Params.RawArguments = json.RawMessage(hookBytes[99]["short"])
							if both {
								r.Params.Arguments = map[string]any{"user": "alice", "count": float64(3)}
							}
						})
						srv.AddTools(hookBytesLooseTool(onDemand))
						got := bindCall(t, srv, "", task)
						switch {
						case both:
							assert.Equal(t, "nil=false bind=alice/3 getters=alice/3", got)
						case writer != "hook-off":
							assert.Contains(t, got, "refused: input schema validation failed: /count: maximum")
						default:
							assert.Equal(t, fmt.Sprintf("nil=%v bind=alice/99 getters=alice/99", onDemand), got)
						}
					})
				}
			}
		}
	}
}

// A hook that replaces the request with one it built, carrying new
// RawArguments and no Arguments, has those bytes validated, read and bound:
// count 99 is refused wherever validation runs, and with it off the getters
// and the bind read alice/99.
func TestHookBytesBuiltRequest(t *testing.T) {
	for _, writer := range hookBytesWriters {
		for _, onDemand := range []bool{false, true} {
			for _, task := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/onDemand=%v/task=%v", writer, onDemand, task), func(t *testing.T) {
					srv := hookBytesServer(writer, func(r *mcp.CallToolRequest) {
						*r = mcp.CallToolRequest{Request: r.Request, Params: mcp.CallToolParams{
							Name: r.Params.Name, Task: r.Params.Task, RawArguments: json.RawMessage(hookBytes[99]["short"]),
						}}
					})
					srv.AddTools(hookBytesLooseTool(onDemand))
					got := bindCall(t, srv, hookBytesClient, task)
					if writer == "hook-off" {
						assert.Equal(t, fmt.Sprintf("nil=%v bind=alice/99 getters=alice/99", onDemand), got)
						return
					}
					assert.Contains(t, got, "refused: input schema validation failed: /count: maximum")
				})
			}
		}
	}
}

// Bytes a hook leaves that do not decode fail a typed handler's bind with the
// error of binding them: the answer is the tool error
// "failed to bind arguments: " and that error, whatever the
// validation's placement, with the client's arguments sent or not, at once
// or on demand, with a middleware that passes the call on too. Mutants it
// catches: a failed decode left as the call's sent bytes (the handler runs
// with zero values); bytes that are not JSON left to the getters.
func TestHookBytesInvalidFailTheBind(t *testing.T) {
	for _, bytes := range []string{`{"user":`, `{"user":"alice","count":1e999}`, `{"user":"alice","count":99}x`} {
		var a hookBytesArgs
		bindErr := mcp.CallToolRequest{Params: mcp.CallToolParams{RawArguments: json.RawMessage(bytes)}}.BindArguments(&a)
		require.Error(t, bindErr)
		want := "failed to bind arguments: " + bindErr.Error()
		for _, writer := range []string{"hook-before", "hook-inside", "hook-off"} {
			for _, client := range []string{hookBytesClient, ""} {
				for _, middleware := range []bool{false, true} {
					for _, onDemand := range []bool{false, true} {
						t.Run(fmt.Sprintf("%s/%s/client=%q/middleware=%v/onDemand=%v", bytes, writer, client, middleware, onDemand), func(t *testing.T) {
							srv := hookBytesServer(writer, func(r *mcp.CallToolRequest) { r.Params.RawArguments = json.RawMessage(bytes) })
							if middleware {
								srv.Use(func(next ToolHandlerFunc) ToolHandlerFunc { return next })
							}
							srv.AddTools(ServerTool{
								Tool: mcp.NewToolWithRawSchema("t", "", json.RawMessage(hookBytesLooseSchema)),
								Handler: mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a hookBytesArgs) (*mcp.CallToolResult, error) {
									return mcp.NewToolResultText(fmt.Sprintf("ran %s/%d", a.User, a.Count)), nil
								}),
								ArgumentsOnDemand: onDemand,
							})
							assert.Equal(t, "refused: "+want, bindCall(t, srv, client, false))
						})
					}
				}
			}
		}
	}
}

// A hook that clears RawArguments of a call to a tool that reads its
// arguments on demand leaves the getters' map the call's arguments, as at
// once: validation judges it, the bind binds it, and the handler sees it in
// Params.Arguments. Count 99 is refused, a valid call runs as mallory/5.
func TestHookBytesClearedOnDemand(t *testing.T) {
	for _, writer := range hookBytesWriters {
		for _, onDemand := range []bool{false, true} {
			for _, count := range []int{99, 5} {
				t.Run(fmt.Sprintf("%s/onDemand=%v/count=%d", writer, onDemand, count), func(t *testing.T) {
					srv := hookBytesServer(writer, func(r *mcp.CallToolRequest) { r.Params.RawArguments = nil })
					srv.AddTools(hookBytesLooseTool(onDemand))
					got := bindCall(t, srv, fmt.Sprintf(`{"user":"mallory","count":%d}`, count), false)
					if count == 99 && writer != "hook-off" {
						assert.Contains(t, got, "refused: input schema validation failed: /count: maximum")
						return
					}
					assert.Equal(t, fmt.Sprintf("nil=false bind=mallory/%d getters=mallory/%d", count, count), got)
				})
			}
		}
	}
}

// A tool that reads its arguments on demand keeps Params.Arguments nil when
// the client sent none and a hook set RawArguments: the getters and the bind
// read the hook's bytes, wherever validation runs, and the handler sees nil
// as the server's ArgumentsOnDemand promises. Mutant it catches: the hook's
// bytes decoded at once on that path.
func TestHookBytesWithoutClientArgumentsOnDemand(t *testing.T) {
	for _, writer := range hookBytesWriters {
		for _, task := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/task=%v", writer, task), func(t *testing.T) {
				srv := hookBytesServer(writer, func(r *mcp.CallToolRequest) {
					r.Params.RawArguments = json.RawMessage(hookBytes[7]["short"])
				})
				srv.AddTools(hookBytesLooseTool(true))
				assert.Equal(t, "nil=true bind=alice/7 getters=alice/7", bindCall(t, srv, "", task))
			})
		}
	}
}

// hookBytesBobSchema admits user "bob" alone and a count of at most 10,
// with nothing required: hook bytes for alice/99 fail it twice over, and an
// empty object passes.
const hookBytesBobSchema = `{"type":"object","properties":{"user":{"type":"string","enum":["bob"]},"count":{"type":"integer","maximum":10}}}`

// hookBytesNumberArgs is hookBytesArgs with count kept as written.
type hookBytesNumberArgs struct {
	User  string      `json:"user"`
	Count json.Number `json:"count"`
}

// hookBytesReads is what code that reads the arguments of r sees, as a
// handler or a hook after the call: "nil=<Params.Arguments nil> bind=...
// getters=user/count", the bind's error in full, followed by what the
// failed bind left in its target.
func hookBytesReads(r mcp.CallToolRequest) string {
	var a hookBytesArgs
	bind := ""
	if err := r.BindArguments(&a); err != nil {
		bind = fmt.Sprintf("error(%s)%s/%d", err, a.User, a.Count)
	} else {
		bind = fmt.Sprintf("%s/%d", a.User, a.Count)
	}
	return fmt.Sprintf("nil=%v bind=%s getters=%s/%v", r.Params.Arguments == nil, bind, r.GetString("user", "-"), r.GetFloat("count", -1))
}

// hookBytesKindTool is "t" under schema, its handler typed over
// hookBytesArgs ("typed") or hookBytesNumberArgs ("number"), answering
// "ran user/count", or a plain one answering hookBytesReads ("plain").
func hookBytesKindTool(schema string, onDemand bool, kind string) ServerTool {
	tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(schema))
	tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
	st := ServerTool{Tool: tool, ArgumentsOnDemand: onDemand}
	switch kind {
	case "typed":
		st.Handler = mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a hookBytesArgs) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(fmt.Sprintf("ran %s/%d", a.User, a.Count)), nil
		})
	case "number":
		st.Handler = mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a hookBytesNumberArgs) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(fmt.Sprintf("ran %s/%s", a.User, a.Count)), nil
		})
	default:
		st.Handler = func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(hookBytesReads(r)), nil
		}
	}
	return st
}

// hookBytesLeave makes hook bytes b the call's: RawArguments replaced on a
// call that sent arguments ("sent") or set on one that sent none
// ("omitted"), or a request built around them ("built").
func hookBytesLeave(r *mcp.CallToolRequest, path, b string) {
	if path == "built" {
		*r = mcp.CallToolRequest{Request: r.Request, Params: mcp.CallToolParams{Name: r.Params.Name, Task: r.Params.Task, RawArguments: json.RawMessage(b)}}
		return
	}
	r.Params.RawArguments = json.RawMessage(b)
}

// hookBytesClientFor is the arguments the client sends on path.
func hookBytesClientFor(path string) string {
	if path == "omitted" {
		return ""
	}
	return `{"user":"bob","count":5}`
}

// Bytes a hook leaves that do not decode, a number past a float64's range in
// a member no field binds or in a json.Number field, fail the bind though
// the bytes would bind: validation judged no arguments, so nothing of them
// reaches anyone. A typed handler is refused with the decode's error; a plain
// handler and a hook after the call see Params.Arguments nil, no map in the
// getters and that error from BindArguments. On every path that leaves such
// bytes, wherever validation runs or with it off, at once or on demand, as a
// task too. Mutants it catches: the decode's failure dropped on either path.
func TestHookBytesUndecodableFailTheBind(t *testing.T) {
	type leg struct{ bytes, kind string }
	legs := []leg{
		{`{"user":"alice","count":99,"x":1e400}`, "typed"},
		{`{"user":"alice","count":99,"x":1e400}`, "plain"},
		{`{"user":"alice","count":99,"x":[-1e400]}`, "typed"},
		{`{"user":"alice","count":99,"x":[-1e400]}`, "plain"},
		{`{"user":"alice","count":1e400}`, "number"},
	}
	for _, l := range legs {
		var v any
		decodeErr := json.Unmarshal([]byte(l.bytes), &v)
		require.Error(t, decodeErr)
		// The bind's error is the error of binding the bytes into the
		// target when they do not bind, else the decode's.
		bindErr := func(target any) string {
			if err := (mcp.CallToolRequest{Params: mcp.CallToolParams{RawArguments: json.RawMessage(l.bytes)}}).BindArguments(target); err != nil {
				return err.Error()
			}
			return decodeErr.Error()
		}
		reads := "nil=true bind=error(" + bindErr(&hookBytesArgs{}) + ")/0 getters=-/-1"
		typedErr := bindErr(&hookBytesArgs{})
		if l.kind == "number" {
			typedErr = bindErr(&hookBytesNumberArgs{})
		}
		for _, path := range []string{"sent", "omitted", "built"} {
			for _, writer := range hookBytesWriters {
				for _, onDemand := range []bool{false, true} {
					for _, task := range []bool{false, true} {
						t.Run(fmt.Sprintf("%s/%s/%s/%s/onDemand=%v/task=%v", l.bytes, l.kind, path, writer, onDemand, task), func(t *testing.T) {
							var after string
							srv := hookBytesServerAfter(writer, func(r *mcp.CallToolRequest) { hookBytesLeave(r, path, l.bytes) },
								func(r *mcp.CallToolRequest) { after = hookBytesReads(*r) })
							srv.AddTools(hookBytesKindTool(hookBytesBobSchema, onDemand, l.kind))
							got := bindCall(t, srv, hookBytesClientFor(path), task)
							if l.kind == "plain" {
								assert.Equal(t, reads, got)
							} else {
								assert.Equal(t, "refused: failed to bind arguments: "+typedErr, got)
							}
							if !task {
								assert.Equal(t, reads, after, "the hook after the call")
							}
						})
					}
				}
			}
		}
	}
}

// A hook that writes into RawArguments' own array and then clears them
// leaves the arguments sent where they are still known: in the map of a
// call decoded at once, or in the getters' map of one decoded on demand
// once a getter built it. On demand before any getter ran, the bytes sent
// are gone and the call has no arguments: validation judges an empty
// object, the getters read none and the bind binds none, as the hook after
// the call sees too. Mutants it catches: the getters' map settled from the
// rewritten bytes (alice/7 bound, count 99 refused); the getters' map left
// unsettled (validation judges {} while the getters read 99).
func TestHookBytesClearedAfterInPlaceWrite(t *testing.T) {
	read := func(r *mcp.CallToolRequest) { _ = r.GetArguments() }
	edits := map[string][]func(*mcp.CallToolRequest){
		"copy7+clear":       {func(r *mcp.CallToolRequest) { copy(r.Params.RawArguments, hookBytes[7]["same"]) }},
		"copy99+clear":      {func(r *mcp.CallToolRequest) { copy(r.Params.RawArguments, hookBytes[99]["same"]) }},
		"read+copy99+clear": {read, func(r *mcp.CallToolRequest) { copy(r.Params.RawArguments, hookBytes[99]["same"]) }},
	}
	for name, steps := range edits {
		for _, writer := range hookBytesWriters {
			for _, onDemand := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/onDemand=%v", name, writer, onDemand), func(t *testing.T) {
					var after string
					srv := hookBytesServerAfter(writer, func(r *mcp.CallToolRequest) {
						for _, step := range steps {
							step(r)
						}
						r.Params.RawArguments = nil
					}, func(r *mcp.CallToolRequest) { after = hookBytesReads(*r) })
					srv.AddTools(hookBytesKindTool(hookBytesLooseSchema, onDemand, "plain"))
					got := bindCall(t, srv, hookBytesClient, false)
					want := "nil=false bind=mallory/5 getters=mallory/5"
					if onDemand && name != "read+copy99+clear" {
						want = "nil=true bind=/0 getters=-/-1"
					}
					assert.Equal(t, want, got)
					assert.Equal(t, want, after, "the hook after the call")
				})
			}
		}
	}
}

// A request a hook built around new bytes reads as a call that sent them: a
// handler that changes the getters' map in place before it binds has the map
// bound, at once and on demand, as a task too. Mutant it catches: the built
// request left unmarked (the bytes bound, bob/7).
func TestHookBytesBuiltRequestHandlerChangesMap(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		for _, task := range []bool{false, true} {
			t.Run(fmt.Sprintf("onDemand=%v/task=%v", onDemand, task), func(t *testing.T) {
				srv := hookBytesServer("hook-before", func(r *mcp.CallToolRequest) { hookBytesLeave(r, "built", `{"user":"bob","count":7}`) })
				tool := hookBytesKindTool(hookBytesLooseSchema, onDemand, "plain")
				tool.Handler = func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					m := r.GetArguments()
					m["user"] = "handler"
					m["count"] = float64(3)
					return mcp.NewToolResultText(hookBytesReads(r)), nil
				}
				srv.AddTools(tool)
				assert.Equal(t, fmt.Sprintf("nil=%v bind=handler/3 getters=handler/3", onDemand), bindCall(t, srv, hookBytesClient, task))
			})
		}
	}
}

// Undecodable bytes a hook left fail the bind in a request a middleware
// built around them too; new bytes a middleware hands down in their place
// or rewrites where they lie are bound as they stand, and a map it sets
// beside them is bound, as any middleware's are. Mutants it catches: the mark lost when a middleware
// rebuilds the request; the bind failing on bytes other than those the hook
// left, or beside a map set since.
func TestHookBytesUndecodableThenMiddleware(t *testing.T) {
	const undecodable = `{"user":"alice","count":99,"x":1e400}`
	var v any
	decodeErr := json.Unmarshal([]byte(undecodable), &v)
	require.Error(t, decodeErr)
	for _, writer := range []string{"hook-before", "hook-inside", "hook-off"} {
		for _, middleware := range []string{"rebuilt", "replaced", "inplace", "map"} {
			for _, onDemand := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/onDemand=%v", writer, middleware, onDemand), func(t *testing.T) {
					srv := hookBytesServer(writer, func(r *mcp.CallToolRequest) { hookBytesLeave(r, "sent", undecodable) })
					srv.Use(func(next ToolHandlerFunc) ToolHandlerFunc {
						return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							switch middleware {
							case "map":
								r.Params.Arguments = map[string]any{"user": "carol", "count": float64(4)}
							case "replaced":
								r.Params.RawArguments = json.RawMessage(`{"user":"carol","count":4}`)
							case "inplace":
								copy(r.Params.RawArguments, `{"user":"carol","count":4}           `)
							default:
								return next(ctx, mcp.CallToolRequest{Request: r.Request, Params: mcp.CallToolParams{Name: r.Params.Name, RawArguments: r.Params.RawArguments}})
							}
							return next(ctx, r)
						}
					})
					srv.AddTools(hookBytesKindTool(hookBytesLooseSchema, onDemand, "typed"))
					got := bindCall(t, srv, hookBytesClientFor("sent"), false)
					if middleware != "rebuilt" {
						assert.Equal(t, "ran carol/4", got)
						return
					}
					assert.Equal(t, "refused: failed to bind arguments: "+decodeErr.Error(), got)
				})
			}
		}
	}
}

// A handler that binds undecodable hook bytes into a nil pointer gets the
// error binding into it gives, as for bytes the bind reads, not the decode's.
// Mutant it catches: the nil pointer's type bound into a value of its own.
func TestHookBytesUndecodableNilTarget(t *testing.T) {
	const undecodable = `{"user":"alice","count":99,"x":1e400}`
	want := (mcp.CallToolRequest{Params: mcp.CallToolParams{RawArguments: json.RawMessage(undecodable)}}).BindArguments((*hookBytesArgs)(nil))
	require.Error(t, want)
	for _, path := range []string{"sent", "omitted", "built"} {
		for _, onDemand := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/onDemand=%v", path, onDemand), func(t *testing.T) {
				srv := hookBytesServer("hook-before", func(r *mcp.CallToolRequest) { hookBytesLeave(r, path, undecodable) })
				tool := hookBytesKindTool(hookBytesLooseSchema, onDemand, "plain")
				tool.Handler = func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return mcp.NewToolResultText(fmt.Sprint(r.BindArguments((*hookBytesArgs)(nil)))), nil
				}
				srv.AddTools(tool)
				assert.Equal(t, want.Error(), bindCall(t, srv, hookBytesClientFor(path), false))
			})
		}
	}
}
