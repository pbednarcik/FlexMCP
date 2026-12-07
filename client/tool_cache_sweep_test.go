package client

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/client/transport"
	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/pbednarcik/flexmcp/server"
)

// boundTool is the definition of a tool called name with one parameter bound
// to a header, so that the tool cache keeps it.
func boundTool(name string) string {
	return `{"name":` + strconv.Quote(name) + `,"inputSchema":{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}}`
}

// listingScript answers tools/list with the tools named, each bound to a
// header, one listing per call, and the previous listing's definitions are
// the ones replaced.
func listingScript(listings ...[]string) func(context.Context, int, transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	listed := 0
	return modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		names := listings[min(listed, len(listings)-1)]
		listed++
		tools := make([]json.RawMessage, 0, len(names))
		for _, name := range names {
			tools = append(tools, json.RawMessage(boundTool(name)))
		}
		encoded, err := json.Marshal(map[string]any{"tools": tools})
		if err != nil {
			return nil, err
		}
		return resultResponse(request, string(encoded)), nil
	})
}

// knows reports whether c keeps the tool called name, as a tools/call
// naming it would find it.
func knows(c *Client, name string) bool {
	_, ok := c.toolForCall(json.RawMessage(`{"name":"` + name + `"}`))
	return ok
}

// A complete listing replaces the cached tool definitions: a tool the
// server stopped listing is no longer known.
func TestACompleteListingReplacesTheToolCache(t *testing.T) {
	tr := &scriptedHTTPTransport{scriptedTransport{respond: listingScript([]string{"a", "b"}, []string{"b"})}}
	c := NewClient(tr)
	require.NoError(t, c.Start(t.Context()))
	_, err := c.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)

	_, err = c.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	require.True(t, knows(c, "a"), "a is known after the first listing")

	_, err = c.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	assert.False(t, knows(c, "a"), "a is forgotten after a listing without it")
	assert.True(t, knows(c, "b"))
}

// A connection that mirrors no headers keeps no tool cache, not even of a
// tool that binds a header, by a whole listing or by a page.
func TestATransportWithoutHeadersKeepsNoToolCache(t *testing.T) {
	s := server.NewMCPServer("test-server", "1.0.0", server.WithToolCapabilities(true))
	s.AddTool(mcp.NewToolWithRawSchema("a", "", json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}`)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})
	c := connectInProcess(t, s, "")

	_, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	_, err = c.ListToolsByPage(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	c.toolsMu.RLock()
	defer c.toolsMu.RUnlock()
	assert.Empty(t, c.knownTools)
}

// pagedListingScript answers tools/list in pages: a cursor names the page,
// the first page is the one asked for without one.
func pagedListingScript(pages map[string]string) func(context.Context, int, transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	return modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		var params struct {
			Cursor string `json:"cursor"`
		}
		encoded, err := json.Marshal(request.Params)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(encoded, &params); err != nil {
			return nil, err
		}
		return resultResponse(request, pages[params.Cursor]), nil
	})
}

// A walk that starts at a caller's cursor is not the server's whole list:
// its pages merge into the cache, and the tools of the pages before it stay
// known.
func TestAWalkFromACursorMergesIntoTheToolCache(t *testing.T) {
	tr := &scriptedHTTPTransport{scriptedTransport{respond: pagedListingScript(map[string]string{
		"":   `{"tools":[` + boundTool("a") + `],"nextCursor":"p2"}`,
		"p2": `{"tools":[` + boundTool("b") + `]}`,
	})}}
	c := NewClient(tr)
	require.NoError(t, c.Start(t.Context()))
	_, err := c.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)

	_, err = c.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	require.True(t, knows(c, "a"), "a is known after the whole walk")

	cursor := mcp.Cursor("p2")
	request := mcp.ListToolsRequest{}
	request.Params.Cursor = &cursor
	_, err = c.ListTools(t.Context(), request)
	require.NoError(t, err)
	assert.True(t, knows(c, "a"), "a stays known after a walk from a later page")
	assert.True(t, knows(c, "b"))
}

// A walk from a cursor on a client that has listed nothing yet keeps the
// tools of its pages, so a call to one of them mirrors its headers.
func TestAWalkFromACursorKeepsItsTools(t *testing.T) {
	tr := &scriptedHTTPTransport{scriptedTransport{respond: pagedListingScript(map[string]string{
		"":   `{"tools":[` + boundTool("a") + `],"nextCursor":"p2"}`,
		"p2": `{"tools":[` + boundTool("b") + `]}`,
	})}}
	c := NewClient(tr)
	require.NoError(t, c.Start(t.Context()))
	_, err := c.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)

	cursor := mcp.Cursor("p2")
	request := mcp.ListToolsRequest{}
	request.Params.Cursor = &cursor
	_, err = c.ListTools(t.Context(), request)
	require.NoError(t, err)
	assert.True(t, knows(c, "b"), "b is known after a walk from its page")
	assert.False(t, knows(c, "a"), "a was on no page walked")
}

// IterTools caches as ListTools does: a walk from the first page to the last
// is the server's whole list and replaces the cache, while a walk the caller
// stops early only merges its pages.
func TestACompleteIterationReplacesTheToolCache(t *testing.T) {
	iterate := func(c *Client, stopEarly bool) {
		for _, err := range c.IterTools(t.Context(), mcp.ListToolsRequest{}) {
			require.NoError(t, err)
			if stopEarly {
				break
			}
		}
	}
	for name, stopEarly := range map[string]bool{"complete": false, "stopped early": true} {
		t.Run(name, func(t *testing.T) {
			tr := &scriptedHTTPTransport{scriptedTransport{respond: listingScript([]string{"a", "b"}, []string{"b"})}}
			c := NewClient(tr)
			require.NoError(t, c.Start(t.Context()))
			_, err := c.Initialize(t.Context(), mcp.InitializeRequest{})
			require.NoError(t, err)

			iterate(c, false)
			require.True(t, knows(c, "a"), "a is known after the first listing")

			iterate(c, stopEarly)
			assert.Equal(t, stopEarly, knows(c, "a"),
				"a is forgotten only after a complete walk without it")
			assert.True(t, knows(c, "b"))
		})
	}
}
