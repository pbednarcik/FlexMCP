package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// handArgs is what the hand-built tool's typed handler binds.
type handArgs struct {
	User string  `json:"user"`
	Age  float64 `json:"age"`
	Meta struct {
		Location string `json:"location"`
	} `json:"meta"`
	Key string `json:"key"`
}

// handHandler answers what it bound as user|age|location|key.
func handHandler() ToolHandlerFunc {
	return mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a handArgs) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(fmt.Sprintf("%s|%v|%s|%s", a.User, a.Age, a.Meta.Location, a.Key)), nil
	})
}

// A typed handler binds the member input validation judged, never one whose
// name differs from a property's only by case: on a tool whose schema is
// built by hand, and so admits other members, validation on or off, the
// bound value is the exact member's and a variant alone binds nothing. A
// schema derived from the struct refuses the variant. Mutant it catches: M1,
// BindArguments back to json.Unmarshal.
func TestTypedHandlerBindsWhatValidationJudged(t *testing.T) {
	hand := mcp.NewTool("hand",
		mcp.WithString("user", mcp.Enum("alice", "bob")),
		mcp.WithNumber("age", mcp.Max(150)),
		mcp.WithObject("meta", mcp.Properties(map[string]any{"location": map[string]any{"type": "string", "maxLength": 3}})),
		mcp.WithString("key", mcp.Enum("ok")),
	)
	for _, validate := range []bool{false, true} {
		for _, tc := range []struct{ body, want string }{
			{`{"user":"alice","User":"mallory"}`, "alice|0||"},
			{`{"User":"mallory","user":"alice"}`, "alice|0||"},
			{`{"User":"mallory"}`, "|0||"},
			{`{"USER":"mallory"}`, "|0||"},
			{`{"user":"alice","age":1,"Age":999}`, "alice|1||"},
			{`{"meta":{"location":"abc","Location":"toolong"}}`, "|0|abc|"},
			{"{\"key\":\"ok\",\"\u212aey\":\"evil\"}", "|0||ok"},
			{`{"user":"alice","user":"bob"}`, "bob|0||"},
		} {
			t.Run(fmt.Sprintf("validate=%v/%s", validate, tc.body), func(t *testing.T) {
				opts := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true)}
				if validate {
					opts = append(opts, WithInputSchemaValidation())
				}
				srv := NewMCPServer("test", "1.0.0", opts...)
				tool := hand
				tool.Name = "t"
				tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
				srv.AddTool(tool, handHandler())
				for _, task := range []bool{false, true} {
					assert.Equal(t, tc.want, bindCall(t, srv, tc.body, task), "task %v", task)
				}
			})
		}
	}
	t.Run("derived schema", func(t *testing.T) {
		srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
		srv.AddTool(mcp.NewTool("t", mcp.WithInputSchema[handArgs]()), handHandler())
		got := bindCall(t, srv, `{"user":"alice","User":"mallory"}`, false)
		assert.Contains(t, got, "refused: ")
		assert.Contains(t, got, "additional properties")
	})
}

// A typed handler binds the member the Mcp-Param header mirrors, the one the
// header check compared: a variant beside it binds nothing. Mutant it
// catches: M1.
func TestTypedHandlerBindsTheParamHeaderValue(t *testing.T) {
	srv := NewMCPServer("header-test", "1.0.0", WithToolCapabilities(true))
	srv.AddTool(
		mcp.NewToolWithRawSchema("query", "runs a query", json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}`)),
		mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a struct {
			Region string `json:"region"`
		}) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ran in " + a.Region), nil
		}),
	)
	httpServer := httptest.NewServer(NewStreamableHTTPServer(srv))
	t.Cleanup(httpServer.Close)
	meta, err := json.Marshal(modernMeta())
	require.NoError(t, err)
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":{"region":"us","Region":"eu"},"_meta":` + string(meta) + `}}`)
	response := postRawWithHeaders(t, httpServer.URL, body, map[string]string{mcp.HeaderParamPrefix + "Region": "us"})
	require.Equal(t, http.StatusOK, response.StatusCode)
	message := decodeJSONRPC(t, response)
	require.Contains(t, message, "result", "%v", message)
	content := message["result"].(map[string]any)["content"].([]any)
	assert.Equal(t, "ran in us", content[0].(map[string]any)["text"])
}

// The map a before-call hook changed is bound with names as spelled too:
// encoded again its names come sorted, and a variant sorted after the exact
// name must not take its field. Mutant it catches: M3, the changed map
// bound through json.Unmarshal (y).
func TestBindArgumentsChangedMapMatchesNamesAsSpelled(t *testing.T) {
	hooks := &Hooks{}
	hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { r.GetArguments()["other"] = 2.0 })
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithHooks(hooks))
	srv.AddTool(mcp.NewTool("t"), mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a struct {
		UserID string `json:"UserID"`
	}) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("bound " + a.UserID), nil
	}))
	assert.Equal(t, "bound x", bindCall(t, srv, `{"UserID":"x","userid":"y","other":1}`, false))
}
