package server

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listAllNames follows the pages of a list method on srv and returns the
// names it listed, in the order the pages held them.
func listAllNames(t *testing.T, srv *MCPServer, method, items string) []string {
	t.Helper()
	var names []string
	cursor := ""
	for range 20 {
		params := `{}`
		if cursor != "" {
			params = `{"cursor":` + strconv.Quote(cursor) + `}`
		}
		response := srv.HandleMessage(t.Context(), json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`))
		data, err := json.Marshal(response)
		require.NoError(t, err)
		var message struct {
			Result map[string]json.RawMessage `json:"result"`
		}
		require.NoError(t, json.Unmarshal(data, &message), "%s", data)
		var page []struct {
			Name string `json:"name"`
		}
		require.NoError(t, json.Unmarshal(message.Result[items], &page), "%s", data)
		for _, item := range page {
			names = append(names, item.Name)
		}
		next, ok := message.Result["nextCursor"]
		if !ok {
			return names
		}
		require.NoError(t, json.Unmarshal(next, &cursor), "%s", data)
	}
	t.Fatal("the pages did not end")
	return nil
}

// Pages are cut from a list ordered by name, and a filter may hand the list
// back in another order: the filtered list is ordered again, so every tool
// and prompt is listed once, in name order, however the filter ordered them.
func TestPaginationAfterAFilterThatReorders(t *testing.T) {
	reverseTools := func(_ context.Context, tools []mcp.Tool) []mcp.Tool {
		out := slices.Clone(tools)
		slices.Reverse(out)
		return out
	}
	reversePrompts := func(_ context.Context, prompts []mcp.Prompt) []mcp.Prompt {
		out := slices.Clone(prompts)
		slices.Reverse(out)
		return out
	}
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(true), WithPromptCapabilities(true),
		WithPaginationLimit(2), WithToolFilter(reverseTools), WithPromptFilter(reversePrompts))
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		srv.AddTool(mcp.NewTool(name), okHandler)
		srv.AddPrompt(mcp.NewPrompt(name), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return &mcp.GetPromptResult{}, nil
		})
	}
	want := []string{"a", "b", "c", "d", "e"}
	assert.Equal(t, want, listAllNames(t, srv, "tools/list", "tools"))
	assert.Equal(t, want, listAllNames(t, srv, "prompts/list", "prompts"))
}

// A filter may return a slice it keeps and hands to every request: putting
// the list in order leaves that slice as the filter returned it.
func TestPaginationLeavesAFiltersSliceInItsOrder(t *testing.T) {
	kept := []mcp.Tool{mcp.NewTool("c"), mcp.NewTool("b"), mcp.NewTool("a")}
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(true),
		WithToolFilter(func(context.Context, []mcp.Tool) []mcp.Tool { return kept }))
	for _, name := range []string{"a", "b", "c"} {
		srv.AddTool(mcp.NewTool(name), okHandler)
	}
	assert.Equal(t, []string{"a", "b", "c"}, listAllNames(t, srv, "tools/list", "tools"))
	assert.Equal(t, "c", kept[0].Name, "the filter's slice was reordered")
}
