package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// Inside the middleware chain, bytes a middleware hands down that hold what
// the client sent, beside the map decoded from them, are judged once, as the
// call nothing changed is: exactly, so a number past 2^53 at a minimum it
// meets passes, as with no middleware. A map changed beside such bytes is
// still judged, and refused. A byte-equal copy is judged as the sent call;
// bytes that extend the sent ones, or are cut short of them, are not a
// copy and are judged as written. Mutants it catches: the copy judged again
// as its map's float64 round trip (refused); the short-cut taken for a
// changed map (runs); bytes told equal by a prefix (runs, as a task).
func TestInputValidationInsideMiddlewareJudgesACopyOfTheBytesSentOnce(t *testing.T) {
	const schema = `{"type":"object","properties":{"n":{"type":"integer","minimum":9007199254740993}},"required":["n"]}`
	for _, tc := range []struct {
		name string
		mw   func(*mcp.CallToolRequest)
		// refused is what the refusal says, "" when the handler runs.
		refused string
	}{
		{"no middleware", nil, ""},
		{"passed through", func(*mcp.CallToolRequest) {}, ""},
		{"the bytes copied", func(r *mcp.CallToolRequest) { r.Params.RawArguments = bytes.Clone(r.Params.RawArguments) }, ""},
		{"the bytes copied, the map changed in place", func(r *mcp.CallToolRequest) {
			r.Params.RawArguments = bytes.Clone(r.Params.RawArguments)
			r.GetArguments()["n"] = 5.0
		}, "minimum"},
		{"the bytes copied and extended", func(r *mcp.CallToolRequest) {
			r.Params.RawArguments = append(bytes.Clone(r.Params.RawArguments), `,"n":11`...)
		}, "invalid character"},
		{"the bytes copied and cut short", func(r *mcp.CallToolRequest) {
			r.Params.RawArguments = bytes.Clone(r.Params.RawArguments[:len(r.Params.RawArguments)-1])
		}, "unexpected EOF"},
	} {
		for _, task := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/task=%v", tc.name, task), func(t *testing.T) {
				opts := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true), WithInputValidationInsideMiddleware()}
				if tc.mw != nil {
					opts = append(opts, WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
						return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							tc.mw(&r)
							return next(ctx, r)
						}
					}))
				}
				srv := NewMCPServer("test", "1.0.0", opts...)
				var ran atomic.Bool
				tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(schema))
				tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
				srv.AddTool(tool, func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					ran.Store(true)
					var b struct {
						N int64 `json:"n"`
					}
					if err := r.BindArguments(&b); err != nil {
						return nil, err
					}
					return mcp.NewToolResultText(fmt.Sprint(b.N)), nil
				})
				text, isError := hookAnswer(t, hookCall(t, srv, `{"n":9007199254740993}`, task))
				if tc.refused != "" {
					assert.False(t, ran.Load(), "the handler ran")
					assert.True(t, isError, "answer: %s", text)
					assert.Contains(t, text, tc.refused)
					return
				}
				require.False(t, isError, "answer: %s", text)
				assert.Equal(t, "9007199254740993", text)
			})
		}
	}
}
