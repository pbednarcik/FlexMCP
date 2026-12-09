package client

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/client/transport"
	"github.com/pbednarcik/flexmcp/mcp"
)

// pastTheCapServer lists one tool more than the client keeps, each bound to
// Mcp-Param-Region, and refuses a call without that header with -32020, as
// a server checking the header does.
type pastTheCapServer struct {
	mu       sync.Mutex
	listings int
	calls    []http.Header
}

func (s *pastTheCapServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	w.Header().Set("Content-Type", "application/json")
	s.mu.Lock()
	defer s.mu.Unlock()
	switch request.Method {
	case string(mcp.MethodServerDiscover):
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"supportedVersions":[%q],"capabilities":{"tools":{}},"serverInfo":{"name":"s","version":"1"}}}`, request.ID, mcp.ProtocolVersion20260728)
	case string(mcp.MethodToolsList):
		s.listings++
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, request.ID, toolPage("t", maxKnownTools+1, ""))
	case string(mcp.MethodToolsCall):
		s.calls = append(s.calls, r.Header.Clone())
		if r.Header.Get("Mcp-Param-Region") == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":"header mismatch: Mcp-Param-Region: missing header for parameter \"region\"","data":{"header":"Mcp-Param-Region"}}}`, request.ID, mcp.HEADER_MISMATCH)
			return
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"ok"}]}}`, request.ID)
	}
}

// A tool listed past the cap is not kept, so a call to it carries no
// Mcp-Param-* header: a server that checks the header refuses it with
// -32020, the client lists the tools again once and retries once, still
// without the header, since the listing again keeps the tool out, and the
// refusal is the caller's error. A tool within the cap is called with its
// header, as the control.
func TestACallPastTheCapGoesWithoutItsHeaderAndIsRefused(t *testing.T) {
	server := &pastTheCapServer{}
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	trans, err := transport.NewStreamableHTTP(httpServer.URL)
	require.NoError(t, err)
	c := NewClient(trans)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Start(t.Context()))
	_, err = c.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)
	_, err = c.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	past := fmt.Sprintf("t%d", maxKnownTools)
	require.False(t, knows(c, past), "%s, the first tool past the cap, is not known", past)

	call := func(name string) (calls []http.Header, listings int, err error) {
		server.mu.Lock()
		calledBefore, listedBefore := len(server.calls), server.listings
		server.mu.Unlock()
		_, err = c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: name, Arguments: map[string]any{"region": "eu"}}})
		server.mu.Lock()
		defer server.mu.Unlock()
		return server.calls[calledBefore:], server.listings - listedBefore, err
	}

	calls, listings, err := call("t0")
	require.NoError(t, err, "the control, a tool within the cap")
	require.Len(t, calls, 1)
	assert.Equal(t, "eu", calls[0].Get("Mcp-Param-Region"))
	assert.Zero(t, listings)

	calls, listings, err = call(past)
	require.Error(t, err)
	mismatch, ok := asHeaderMismatch(err)
	require.True(t, ok, "the refusal is a header mismatch: %v", err)
	assert.Equal(t, "Mcp-Param-Region", mismatch.Header)
	assert.Equal(t, 1, listings, "the tools are listed again once")
	require.Len(t, calls, 2, "the call and one retry")
	for i, h := range calls {
		assert.Empty(t, h.Values("Mcp-Param-Region"), "call %d carries the header", i)
	}
}
