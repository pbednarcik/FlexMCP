package server

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// A context that carries a version list means that list, even when it is nil
// or empty: a transport that can serve no version says so, rather than have
// every version this SDK implements advertised in its name. Only a context
// that carries no list at all falls back to the default.
func TestSupportedProtocolVersionsAnExplicitEmptyListMeansNone(t *testing.T) {
	tests := []struct {
		name     string
		set      bool
		versions []string
		want     []string
	}{
		{name: "unset falls back to every version", want: mcp.ValidProtocolVersions},
		{name: "an explicit nil list means none", set: true, versions: nil, want: []string{}},
		{name: "an explicit empty list means none", set: true, versions: []string{}, want: []string{}},
		{name: "a subset is kept", set: true, versions: []string{mcp.ProtocolVersion20260728}, want: []string{mcp.ProtocolVersion20260728}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			if tt.set {
				ctx = WithSupportedProtocolVersions(ctx, tt.versions)
			}
			got := SupportedProtocolVersionsFromContext(ctx)
			require.NotNil(t, got, "the list is never nil, so it never goes out as null")
			assert.Equal(t, tt.want, got)
		})
	}

	// server/discover sends the empty list as an array, which a client
	// accepts; a null supportedVersions is refused.
	s := NewMCPServer("discover-versions", "1.0.0")
	ctx := WithSupportedProtocolVersions(t.Context(), nil)
	result, rerr := s.handleDiscover(ctx, nil, mcp.DiscoverRequest{})
	require.Nil(t, rerr)
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"supportedVersions":[]`)

	// So does the -32022 that HandleMessage answers for a version this SDK
	// does not know.
	body := json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2099-01-01","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	refusal, err := json.Marshal(s.HandleMessage(ctx, body))
	require.NoError(t, err)
	assert.Contains(t, string(refusal), `"code":-32022`)
	assert.Contains(t, string(refusal), `"supported":[]`)
}
