package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// nestArgs is what nestTool's typed handler binds.
type nestArgs struct {
	Meta struct {
		Location string `json:"location"`
	} `json:"meta"`
	Tags map[string]string `json:"tags"`
	Ptr  *struct {
		Location string `json:"location"`
	} `json:"ptr"`
}

// nestSchema caps every string at 3 characters and tags at one entry.
const nestSchema = `{"type":"object","additionalProperties":false,"properties":{` +
	`"meta":{"type":"object","additionalProperties":false,"properties":{"location":{"type":"string","maxLength":3}}},` +
	`"tags":{"type":"object","maxProperties":1,"additionalProperties":{"type":"string","maxLength":3}},` +
	`"ptr":{"type":"object","additionalProperties":false,"properties":{"location":{"type":"string","maxLength":3}}}}}`

// nestTool is "t", with nestSchema and a typed handler that answers what it
// bound.
func nestTool(onDemand bool) ServerTool {
	return ServerTool{
		Tool: mcp.NewToolWithRawSchema("t", "", json.RawMessage(nestSchema)),
		Handler: mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a nestArgs) (*mcp.CallToolResult, error) {
			ptr := "<nil>"
			if a.Ptr != nil {
				ptr = a.Ptr.Location
			}
			return mcp.NewToolResultText(fmt.Sprintf("meta=%s tags=%v ptr=%s", a.Meta.Location, a.Tags, ptr)), nil
		}),
		ArgumentsOnDemand: onDemand,
	}
}

// A member sent twice whose value is an object binds as validation judged
// it, the last whole, not merged from both: with no hook, with one, and
// validation off and on. Mutant it catches: BindArguments without the
// repeated-name check (meta=toolong).
func TestBindArgumentsRepeatedMemberBindsTheLast(t *testing.T) {
	for _, validate := range []bool{false, true} {
		for _, hook := range []bool{false, true} {
			for _, onDemand := range []bool{false, true} {
				t.Run(fmt.Sprintf("validate=%v/hook=%v/onDemand=%v", validate, hook, onDemand), func(t *testing.T) {
					opts := []ServerOption{WithToolCapabilities(false)}
					if validate {
						opts = append(opts, WithInputSchemaValidation())
					}
					if hook {
						hooks := &Hooks{}
						hooks.AddBeforeCallTool(func(context.Context, any, *mcp.CallToolRequest) {})
						opts = append(opts, WithHooks(hooks))
					}
					srv := NewMCPServer("test", "1.0.0", opts...)
					srv.AddTools(nestTool(onDemand))
					assert.Equal(t, "meta= tags=map[] ptr=<nil>", bindCall(t, srv, `{"meta":{"location":"toolong"},"meta":{}}`, false))
					assert.Equal(t, "meta= tags=map[b:ok] ptr=<nil>", bindCall(t, srv, `{"tags":{"a":"toolong"},"tags":{"b":"ok"}}`, false))
					assert.Equal(t, "meta= tags=map[] ptr=", bindCall(t, srv, `{"ptr":{"location":"toolong"},"ptr":{}}`, false))
				})
			}
		}
	}
}

// A member the Mcp-Param header mirrors, inside an object sent twice, binds
// as the header check read it, the last whole: an earlier copy's value the
// header never carried does not reach the handler. Mutant it catches:
// BindArguments without the repeated-name check (zone=eu).
func TestTypedHandlerBindsTheLastOfARepeatedHeaderMember(t *testing.T) {
	for _, validate := range []bool{false, true} {
		t.Run(fmt.Sprintf("validate=%v", validate), func(t *testing.T) {
			opts := []ServerOption{WithToolCapabilities(true)}
			if validate {
				opts = append(opts, WithInputSchemaValidation())
			}
			srv := NewMCPServer("header-test", "1.0.0", opts...)
			srv.AddTool(
				mcp.NewToolWithRawSchema("query", "runs a query", json.RawMessage(`{"type":"object","properties":{"filter":{"type":"object","properties":{`+
					`"zone":{"type":"string","x-mcp-header":"Zone","maxLength":2},"note":{"type":"string","maxLength":2}}}}}`)),
				mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a struct {
					Filter struct {
						Zone string `json:"zone"`
						Note string `json:"note"`
					} `json:"filter"`
				}) (*mcp.CallToolResult, error) {
					return mcp.NewToolResultText(fmt.Sprintf("zone=%s note=%s", a.Filter.Zone, a.Filter.Note)), nil
				}),
			)
			httpServer := httptest.NewServer(NewStreamableHTTPServer(srv))
			t.Cleanup(httpServer.Close)
			meta, err := json.Marshal(modernMeta())
			require.NoError(t, err)
			for _, tc := range []struct {
				arguments string
				headers   map[string]string
				want      string
			}{
				{`{"filter":{"zone":"eu"},"filter":{}}`, nil, "zone= note="},
				{`{"filter":{"zone":"eu","note":"toolong"},"filter":{"zone":"us"}}`, map[string]string{mcp.HeaderParamPrefix + "Zone": "us"}, "zone=us note="},
			} {
				body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":` + tc.arguments + `,"_meta":` + string(meta) + `}}`)
				response := postRawWithHeaders(t, httpServer.URL, body, tc.headers)
				require.Equal(t, http.StatusOK, response.StatusCode, tc.arguments)
				message := decodeJSONRPC(t, response)
				require.Contains(t, message, "result", "%v", message)
				content := message["result"].(map[string]any)["content"].([]any)
				assert.Equal(t, tc.want, content[0].(map[string]any)["text"], tc.arguments)
			}
		})
	}
}

// bigArgs is what bigTool's typed handler binds.
type bigArgs struct {
	ID int64  `json:"id"`
	U  uint64 `json:"u"`
}

// bigTool is "t", whose id may be at most 9007199254740995, a number a
// float64 does not hold, with a typed handler that answers what it bound.
func bigTool(onDemand bool) ServerTool {
	return ServerTool{
		Tool: mcp.NewToolWithRawSchema("t", "", json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer","maximum":9007199254740995}}}`)),
		Handler: mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a bigArgs) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(fmt.Sprintf("%d/%d", a.ID, a.U)), nil
		}),
		ArgumentsOnDemand: onDemand,
	}
}

// Arguments that name a member twice bind their numbers as validation judged
// them, exact: the last copy of each member whole, its number as written,
// behind a middleware that changes nothing as with none, and so do arguments
// the comparison of a seen call cannot settle. Mutants it catches: the
// repeated-name bind decoding numbers as float64 (id one past its maximum, a
// uint64 that does not bind); a doubt of the comparison read as a changed
// map, which a seen call binds.
func TestBindArgumentsRepeatedMemberKeepsNumbersExact(t *testing.T) {
	for _, tc := range []struct{ name, arguments, want string }{
		{"no repeat", `{"id":9007199254740995}`, "9007199254740995/0"},
		{"a repeated member beside", `{"id":9007199254740995,"z":0,"z":0}`, "9007199254740995/0"},
		{"a repeated member nested", `{"id":9007199254740995,"o":{"z":0,"z":0}}`, "9007199254740995/0"},
		{"the number repeated", `{"id":1,"id":9007199254740995}`, "9007199254740995/0"},
		{"past the maximum", `{"id":9007199254740996,"z":0,"z":0}`, "refused"},
		{"an escaped name past the comparison's buffer", `{"id":9007199254740995,"\u0061` + strings.Repeat("a", 256) + `":0}`, "9007199254740995/0"},
		{"invalid UTF-8 in a value", `{"id":9007199254740995,"s":"` + "\xff" + `"}`, "9007199254740995/0"},
		{"invalid UTF-8 in a value with an escape", `{"id":9007199254740995,"s":"\u0061` + "\xff" + `"}`, "9007199254740995/0"},
		{"invalid UTF-8 in a name", `{"id":9007199254740995,"` + "\xff" + `":0}`, "9007199254740995/0"},
		{"invalid UTF-8 in a name, nested deep", `{"id":9007199254740995,"o":` + strings.Repeat(`{"a":`, 40) + `{"` + "\xff" + `":0}` + strings.Repeat("}", 40) + `}`, "9007199254740995/0"},
		{"uint64, no repeat", `{"u":18446744073709551615}`, "0/18446744073709551615"},
		{"uint64, a repeated member beside", `{"u":18446744073709551615,"z":0,"z":0}`, "0/18446744073709551615"},
	} {
		for _, onDemand := range []bool{false, true} {
			for _, middleware := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/onDemand=%v/middleware=%v", tc.name, onDemand, middleware), func(t *testing.T) {
					srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
					if middleware {
						srv.Use(func(next ToolHandlerFunc) ToolHandlerFunc {
							return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
								r.GetArguments()
								return next(ctx, r)
							}
						})
					}
					srv.AddTools(bigTool(onDemand))
					got := bindCall(t, srv, tc.arguments, false)
					if tc.want == "refused" {
						assert.Contains(t, got, "refused: input schema validation failed")
						return
					}
					assert.Equal(t, tc.want, got)
				})
			}
		}
	}
}

// A change a middleware made is bound all the same when the arguments name a
// member twice or hold a string the comparison cannot read: the decode that
// settles those finds the change. Mutant it catches: such arguments taken
// for unchanged without the decode (mallory/1000).
func TestBindArgumentsRepeatedMemberFollowsAChange(t *testing.T) {
	for _, arguments := range []string{
		`{"user":"mallory","count":1000,"z":0,"z":0}`,
		`{"user":"mallory","user":"mallory","count":1000}`,
		`{"user":"mallory","count":1000,"s":"` + "\xff" + `"}`,
	} {
		for _, onDemand := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q/onDemand=%v", arguments, onDemand), func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
					return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						rewriteToAlice(&r, true)
						return next(ctx, r)
					}
				}))
				srv.AddTools(bindTool(onDemand))
				assert.Equal(t, "alice/1", bindCall(t, srv, arguments, false))
			})
		}
	}
}
