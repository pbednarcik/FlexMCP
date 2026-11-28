package server

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// A tool's result, decorated without reflection, comes out as the reflective
// copy of the same result does: the same fields, the same bytes.
func TestDecorateToolResultAsByReflection(t *testing.T) {
	s := NewMCPServer("test", "1.0.0")
	for _, tc := range []struct {
		name   string
		result mcp.CallToolResult
	}{
		{"no _meta", mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent("ok")}}},
		{"_meta of its own", mcp.CallToolResult{
			Meta:    &mcp.Meta{ProgressToken: "p-1", AdditionalFields: map[string]any{"kept": true}},
			Content: []mcp.Content{mcp.NewTextContent("ok")},
		}},
		{"an empty _meta", mcp.CallToolResult{Meta: &mcp.Meta{}}},
		{"its own server info", mcp.CallToolResult{
			Meta: &mcp.Meta{AdditionalFields: map[string]any{
				mcp.MetaKeyServerInfo: mcp.Implementation{Name: "other", Version: "2"},
			}},
		}},
		{"its own result type", mcp.CallToolResult{ResultType: mcp.ResultTypeInputRequired}},
		{"structured and an error", mcp.CallToolResult{
			StructuredContent: map[string]any{"n": 1}, IsError: true,
			Content: []mcp.Content{mcp.NewTextContent("bad")},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fast, ok := s.decorateResult(&tc.result, mcp.MethodToolsCall)
			require.True(t, ok)
			slow, ok := s.decorateResult(tc.result, mcp.MethodToolsCall)
			require.True(t, ok)
			got, ok := fast.(*mcp.CallToolResult)
			require.True(t, ok)
			assert.Equal(t, slow.(mcp.CallToolResult), *got)
			gotBytes, err := json.Marshal(got)
			require.NoError(t, err)
			wantBytes, err := json.Marshal(slow)
			require.NoError(t, err)
			assert.Equal(t, string(wantBytes), string(gotBytes))
		})
	}
	nothing, ok := s.decorateResult((*mcp.CallToolResult)(nil), mcp.MethodToolsCall)
	assert.False(t, ok)
	assert.Nil(t, nothing)
}

// Decorating a tool's result costs 4 allocations: the copy and its _meta
// together, the _meta's map and its group, and the response boxed anew; 5
// when the copy was made by reflection and its _meta apart.
func TestDecorateToolResultAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	s := NewMCPServer("test", "1.0.0")
	info := &RequestProtocolInfo{Modern: true, ProtocolVersion: mcp.ProtocolVersion20260728}
	result := mcp.NewToolResultText("ok")
	response := mcp.JSONRPCResponse{Result: result}
	allocs := testing.AllocsPerRun(1000, func() {
		_ = s.decorateResponse(t.Context(), info, mcp.MethodToolsCall, response)
	})
	assert.LessOrEqual(t, allocs, 4.0, "allocations per tool result decorated")
}

// decorationVariants are base as a handler may answer it: with no _meta, a
// _meta of its own, an empty one, its own server info, its own result type,
// and caching hints of its own where the result carries them.
func decorationVariants[T any, P interface {
	*T
	mcp.ResultMetadata
}](base T) map[string]T {
	variants := map[string]T{"no _meta": base}
	for name, meta := range map[string]*mcp.Meta{
		"_meta of its own": {ProgressToken: "p-1", AdditionalFields: map[string]any{"kept": true}},
		"an empty _meta":   {},
		"its own server info": {AdditionalFields: map[string]any{
			mcp.MetaKeyServerInfo: mcp.Implementation{Name: "other", Version: "2"},
		}},
	} {
		variant := base
		P(&variant).SetResultMeta(meta)
		variants[name] = variant
	}
	typed := base
	P(&typed).SetResultType(mcp.ResultTypeInputRequired)
	variants["its own result type"] = typed
	cached := base
	if hints, ok := any(P(&cached)).(mcp.CacheHintSetter); ok {
		hints.SetCacheHints(60000, mcp.CacheScopePublic)
		variants["its own caching hints"] = cached
	}
	return variants
}

// assertDecoratedAsByReflection requires a result decorated without
// reflection, by pointer and by value, to come out as the reflective copy of
// the same result does: the same type, fields and bytes, the handler's own
// result left as it was.
func assertDecoratedAsByReflection[T any, P interface {
	*T
	mcp.ResultMetadata
}](t *testing.T, method mcp.MCPMethod, base T) {
	t.Helper()
	s := NewMCPServer("test", "1.0.0")
	for name, result := range decorationVariants[T, P](base) {
		t.Run(string(method)+"/"+name, func(t *testing.T) {
			before, err := json.Marshal(result)
			require.NoError(t, err)
			for _, held := range []any{result, P(&result)} {
				fast, ok := s.decorateResult(held, method)
				require.True(t, ok)
				slow, ok := s.decorateByReflection(held, method)
				require.True(t, ok)
				assert.IsType(t, held, fast)
				assert.Equal(t, slow, fast)
				gotBytes, err := json.Marshal(fast)
				require.NoError(t, err)
				wantBytes, err := json.Marshal(slow)
				require.NoError(t, err)
				assert.Equal(t, string(wantBytes), string(gotBytes))
			}
			after, err := json.Marshal(result)
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after), "the handler's own result")
		})
	}
	nothing, ok := s.decorateResult(P(nil), method)
	assert.False(t, ok)
	assert.Nil(t, nothing)
}

// The list, read and prompt results are decorated without reflection, by
// pointer and as the generated dispatcher holds them, by value.
func TestDecorateTypedResultsAsByReflection(t *testing.T) {
	assertDecoratedAsByReflection(t, mcp.MethodToolsList, mcp.ListToolsResult{Tools: []mcp.Tool{mcp.NewTool("t")}})
	assertDecoratedAsByReflection(t, mcp.MethodResourcesRead, mcp.ReadResourceResult{
		Contents: []mcp.ResourceContents{mcp.TextResourceContents{URI: "file:///a", Text: "a"}},
	})
	assertDecoratedAsByReflection(t, mcp.MethodPromptsGet, mcp.GetPromptResult{
		Description: "d",
		Messages:    []mcp.PromptMessage{mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent("hi"))},
	})
	assertDecoratedAsByReflection(t, mcp.MethodResourcesList, mcp.ListResourcesResult{
		Resources: []mcp.Resource{mcp.NewResource("file:///a", "a")},
	})
	assertDecoratedAsByReflection(t, mcp.MethodResourcesTemplatesList, mcp.ListResourceTemplatesResult{})
	assertDecoratedAsByReflection(t, mcp.MethodPromptsList, mcp.ListPromptsResult{Prompts: []mcp.Prompt{mcp.NewPrompt("p")}})
}

// Decorating a list, read or prompt result, held by value as the generated
// dispatcher holds it, costs the copy and its _meta together, the _meta's
// map and its group, the copy boxed and the response boxed anew, and for a
// list or read result its caching hints' ttlMs; one more each when the copy
// was made by reflection and its _meta apart.
func TestDecorateTypedResultAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	s := NewMCPServer("test", "1.0.0")
	info := &RequestProtocolInfo{Modern: true, ProtocolVersion: mcp.ProtocolVersion20260728}
	for _, tc := range []struct {
		method  mcp.MCPMethod
		result  any
		ceiling float64
	}{
		{mcp.MethodToolsList, mcp.ListToolsResult{}, 6},
		{mcp.MethodResourcesRead, mcp.ReadResourceResult{}, 6},
		{mcp.MethodPromptsGet, mcp.GetPromptResult{}, 5},
		{mcp.MethodResourcesList, mcp.ListResourcesResult{}, 6},
		{mcp.MethodResourcesTemplatesList, mcp.ListResourceTemplatesResult{}, 6},
		{mcp.MethodPromptsList, mcp.ListPromptsResult{}, 6},
	} {
		t.Run(string(tc.method), func(t *testing.T) {
			response := mcp.JSONRPCResponse{Result: tc.result}
			allocs := testing.AllocsPerRun(1000, func() {
				_ = s.decorateResponse(t.Context(), info, tc.method, response)
			})
			assert.LessOrEqual(t, allocs, tc.ceiling, "allocations per result decorated")
		})
	}
}
