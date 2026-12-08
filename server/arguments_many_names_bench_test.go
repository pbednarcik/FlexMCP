package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
)

// BenchmarkStreamableHTTPToolCallTypedManyNames drives ServeHTTP with one
// modern tools/call per iteration whose arguments hold 200 members, to a
// typed handler: alone and behind a tool middleware that only passes the
// call on.
func BenchmarkStreamableHTTPToolCallTypedManyNames(b *testing.B) {
	type manyArgs struct {
		Region string `json:"region"`
		N198   int    `json:"n198"`
	}
	var arguments strings.Builder
	arguments.WriteString(`{"region":"us-east-1"`)
	for i := range 199 {
		fmt.Fprintf(&arguments, `,"n%d":%d`, i, i)
	}
	arguments.WriteByte('}')
	for _, leg := range []string{"plain", "middleware-passes"} {
		b.Run(leg, func(b *testing.B) {
			opts := []ServerOption{WithToolCapabilities(false)}
			if leg == "middleware-passes" {
				opts = append(opts, WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc { return next }))
			}
			srv := NewMCPServer("bench", "1.0.0", opts...)
			srv.AddTool(mcp.NewToolWithRawSchema("echo", "echoes region", json.RawMessage(`{"type":"object"}`)),
				mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a manyArgs) (*mcp.CallToolResult, error) {
					return mcp.NewToolResultText(fmt.Sprintf("%s/%d", a.Region, a.N198)), nil
				}))
			httpSrv := NewStreamableHTTPServer(srv)
			body, header := modernToolCall(b, json.RawMessage(arguments.String()))
			if w := serveOne(httpSrv, body, header); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"text":"us-east-1/198"`)) {
				b.Fatalf("leg %s: status %d body %.300s", leg, w.Code, w.Body.String())
			}
			b.ReportAllocs()
			for b.Loop() {
				serveOne(httpSrv, body, header)
			}
		})
	}
}
