package server

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// finalPageServer serves four tools, prompts, resources and resource
// templates, a to d, in pages of limit.
func finalPageServer(limit int) *MCPServer {
	s := NewMCPServer("p", "1", WithToolCapabilities(true), WithPromptCapabilities(true),
		WithResourceCapabilities(false, false), WithPaginationLimit(limit))
	for _, name := range []string{"a", "b", "c", "d"} {
		s.AddTool(mcp.NewTool(name), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})
		s.AddPrompt(mcp.Prompt{Name: name}, func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return &mcp.GetPromptResult{}, nil
		})
		s.AddResource(mcp.NewResource("file:///"+name, name), nil)
		s.AddResourceTemplate(mcp.NewResourceTemplate("repo://"+name+"/{path}", name), nil)
	}
	return s
}

// A page carries nextCursor only while elements remain past it: a full final
// page ends the list, rather than send the client after an empty page
// (Utilities.md rows 17-18). Every list does so, in both eras, and the page
// that ends the list has no nextCursor member at all.
func TestPaginationAFullFinalPageCarriesNoCursor(t *testing.T) {
	lists := map[mcp.MCPMethod]string{
		mcp.MethodToolsList:              "tools",
		mcp.MethodPromptsList:            "prompts",
		mcp.MethodResourcesList:          "resources",
		mcp.MethodResourcesTemplatesList: "resourceTemplates",
	}
	pages := []struct {
		limit   int
		cursors []bool
	}{
		{limit: 1, cursors: []bool{true, true, true, false}},
		{limit: 2, cursors: []bool{true, false}},
		{limit: 3, cursors: []bool{true, false}},
		{limit: 4, cursors: []bool{false}},
		{limit: 5, cursors: []bool{false}},
	}
	for method, member := range lists {
		for _, modern := range []bool{false, true} {
			for _, tt := range pages {
				t.Run(fmt.Sprintf("%s/modern=%v/limit=%d", method, modern, tt.limit), func(t *testing.T) {
					srv := finalPageServer(tt.limit)
					var names []string
					var cursors []bool
					params := map[string]any{}
					for range 10 {
						var body json.RawMessage
						if modern {
							body = modernBody(t, method, params, nil)
						} else {
							encoded, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
							require.NoError(t, err)
							body = encoded
						}
						encoded, err := json.Marshal(srv.HandleMessage(t.Context(), body))
						require.NoError(t, err)
						var page struct {
							Result map[string]json.RawMessage `json:"result"`
						}
						require.NoError(t, json.Unmarshal(encoded, &page))
						require.NotNil(t, page.Result, "%s", encoded)
						var elements []struct {
							Name string `json:"name"`
						}
						require.NoError(t, json.Unmarshal(page.Result[member], &elements), "%s", encoded)
						for _, element := range elements {
							names = append(names, element.Name)
						}
						next, has := page.Result["nextCursor"]
						cursors = append(cursors, has)
						if !has {
							break
						}
						var cursor string
						require.NoError(t, json.Unmarshal(next, &cursor), "%s", encoded)
						params = map[string]any{"cursor": cursor}
					}
					assert.Equal(t, []string{"a", "b", "c", "d"}, names)
					assert.Equal(t, tt.cursors, cursors, "pages with a nextCursor member")
				})
			}
		}
	}
}
