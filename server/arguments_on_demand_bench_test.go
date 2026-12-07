package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
)

// BenchmarkStreamableHTTPToolCallOnDemand drives ServeHTTP with one modern
// tools/call per iteration to a tool that reads its arguments at once and to
// the same tool opted in to ServerTool.ArgumentsOnDemand: bench/compare's
// complex call to a typed handler and to one that reads forty of its
// arguments through the getters, and its small call to a typed handler.
func BenchmarkStreamableHTTPToolCallOnDemand(b *testing.B) {
	type smallTypedArgs struct {
		Region string `json:"region"`
	}
	fillers := make([]string, 40)
	for i := range fillers {
		fillers[i] = fmt.Sprintf("p%03d", i)
	}
	for _, leg := range []struct {
		name    string
		complex bool
		getters bool
	}{
		{name: "complex-typed", complex: true},
		{name: "complex-getters", complex: true, getters: true},
		{name: "small-typed"},
	} {
		for _, onDemand := range []bool{false, true} {
			mode := "eager"
			if onDemand {
				mode = "ondemand"
			}
			b.Run(leg.name+"/"+mode, func(b *testing.B) {
				// argumentsNil is what the handler last saw of Params.Arguments.
				var argumentsNil bool
				var handler ToolHandlerFunc
				switch {
				case leg.getters:
					handler = func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						argumentsNil = request.Params.Arguments == nil
						n := 0
						for _, name := range fillers {
							n += len(request.GetString(name, ""))
						}
						if n == 0 {
							return nil, errors.New("no filler arguments")
						}
						return mcp.NewToolResultText(request.GetString("region", "") + complexResultFiller), nil
					}
				case leg.complex:
					handler = mcp.NewTypedToolHandler(func(_ context.Context, request mcp.CallToolRequest, a complexTypedArgs) (*mcp.CallToolResult, error) {
						argumentsNil = request.Params.Arguments == nil
						return mcp.NewToolResultText(a.Region + complexResultFiller), nil
					})
				default:
					handler = mcp.NewTypedToolHandler(func(_ context.Context, request mcp.CallToolRequest, a smallTypedArgs) (*mcp.CallToolResult, error) {
						argumentsNil = request.Params.Arguments == nil
						return mcp.NewToolResultText(a.Region), nil
					})
				}
				schema, arguments := json.RawMessage(smallSchema), json.RawMessage(smallArguments)
				if leg.complex {
					schema, arguments = complexRawSchema(), complexArguments()
				}
				srv := NewMCPServer("bench", "1.0.0", WithToolCapabilities(false))
				srv.AddTools(ServerTool{
					Tool:              mcp.NewToolWithRawSchema("echo", "echoes region", schema),
					Handler:           handler,
					ArgumentsOnDemand: onDemand,
				})
				httpSrv := NewStreamableHTTPServer(srv)
				body, header := modernToolCall(b, arguments)

				// One call outside the loop proves the leg answers the region,
				// its handler given Params.Arguments nil under the opt-in alone.
				w := serveOne(httpSrv, body, header)
				if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"text":"us-east-1`)) || argumentsNil != onDemand {
					b.Fatalf("leg %s/%s: status %d, Params.Arguments nil %v, body %.300s", leg.name, mode, w.Code, argumentsNil, w.Body.String())
				}

				b.ReportAllocs()
				for b.Loop() {
					serveOne(httpSrv, body, header)
				}
			})
		}
	}
}

// BenchmarkStreamableHTTPToolCallTypedExposed drives ServeHTTP with
// bench/compare's complex call to a typed handler: alone, behind a before-call
// hook that only reads, behind a tool middleware that only passes the call
// on, and behind a hook that changes one argument in place, with validation
// off and on. Every leg but the first is a call whose typed handler compares
// the arguments with what was sent; the last binds the changed map.
func BenchmarkStreamableHTTPToolCallTypedExposed(b *testing.B) {
	for _, leg := range []string{"plain", "hook-reads", "middleware-passes", "hook-in-place"} {
		for _, validate := range []bool{false, true} {
			name := leg + "/novalidate"
			if validate {
				name = leg + "/validate"
			}
			b.Run(name, func(b *testing.B) {
				opts := []ServerOption{WithToolCapabilities(false)}
				if validate {
					opts = append(opts, WithInputSchemaValidation())
				}
				switch leg {
				case "hook-reads", "hook-in-place":
					hooks := &Hooks{}
					inPlace := leg == "hook-in-place"
					hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) {
						if inPlace {
							r.GetArguments()["changed"] = true
						} else {
							_ = r.GetString("region", "")
						}
					})
					opts = append(opts, WithHooks(hooks))
				case "middleware-passes":
					opts = append(opts, WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc { return next }))
				}
				srv := NewMCPServer("bench", "1.0.0", opts...)
				srv.AddTool(mcp.NewToolWithRawSchema("echo", "echoes region", complexRawSchema()),
					mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a complexTypedArgs) (*mcp.CallToolResult, error) {
						return mcp.NewToolResultText(a.Region + complexResultFiller), nil
					}))
				httpSrv := NewStreamableHTTPServer(srv)
				body, header := modernToolCall(b, complexArguments())
				if w := serveOne(httpSrv, body, header); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"text":"us-east-1`)) {
					b.Fatalf("leg %s: status %d body %.300s", name, w.Code, w.Body.String())
				}
				b.ReportAllocs()
				for b.Loop() {
					serveOne(httpSrv, body, header)
				}
			})
		}
	}
}
