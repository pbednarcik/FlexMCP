package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// modernMeta builds the per-request _meta every request must carry from
// protocol version 2026-07-28 onward.
func modernMeta() map[string]any {
	return map[string]any{
		mcp.MetaKeyProtocolVersion: mcp.ProtocolVersion20260728,
		mcp.MetaKeyClientInfo: map[string]any{
			"name":    "test-client",
			"version": "1.0.0",
		},
		mcp.MetaKeyClientCapabilities: map[string]any{},
	}
}

// postModern sends a modern JSON-RPC request with the headers SEP-2243
// requires, and returns the raw HTTP response.
func postModern(t *testing.T, url string, method mcp.MCPMethod, params map[string]any) *http.Response {
	t.Helper()
	return postModernWithMeta(t, url, method, params, modernMeta())
}

// postModernWithMeta is postModern with the request's _meta supplied by the
// caller.
func postModernWithMeta(t *testing.T, url string, method mcp.MCPMethod, params, meta map[string]any) *http.Response {
	t.Helper()

	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = meta

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	req.Header.Set(mcp.HeaderMethod, string(method))

	rawParams, err := json.Marshal(params)
	require.NoError(t, err)
	if name, ok := mcp.ExtractHeaderName(method, rawParams); ok {
		encoded, ok := mcp.EncodeHeaderValue(name)
		require.True(t, ok)
		req.Header.Set(mcp.HeaderName, encoded)
	}

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func decodeJSONRPC(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	var message map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&message))
	return message
}

func newModernTestServer(t *testing.T, opts ...ServerOption) *httptest.Server {
	t.Helper()

	base := []ServerOption{
		WithToolCapabilities(true),
		WithResourceCapabilities(true, true),
		WithPromptCapabilities(true),
		WithInstructions("be helpful"),
	}
	mcpServer := NewMCPServer("modern-test", "1.0.0", append(base, opts...)...)
	mcpServer.AddTool(
		mcp.NewTool("greet", mcp.WithString("name", mcp.Description("who to greet"))),
		func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("hello " + request.GetString("name", "world")), nil
		},
	)

	httpServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	t.Cleanup(httpServer.Close)
	return httpServer
}

func TestModernProtocol_Discover(t *testing.T) {
	srv := newModernTestServer(t)

	resp := postModern(t, srv.URL, mcp.MethodServerDiscover, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	message := decodeJSONRPC(t, resp)
	result, ok := message["result"].(map[string]any)
	require.True(t, ok, "expected a result, got %v", message)

	// The server must advertise the versions it can serve, newest first.
	versions, ok := result["supportedVersions"].([]any)
	require.True(t, ok)
	assert.Equal(t, mcp.ProtocolVersion20260728, versions[0])

	// Every modern result carries resultType and the server identity.
	assert.Equal(t, string(mcp.ResultTypeComplete), result["resultType"])
	meta, ok := result["_meta"].(map[string]any)
	require.True(t, ok, "expected _meta on the result")
	serverInfo, ok := meta[mcp.MetaKeyServerInfo].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "modern-test", serverInfo["name"])

	// server/discover is a cacheable result (SEP-2549). With no hints
	// configured the scope is the fail-closed default.
	assert.Contains(t, result, "ttlMs")
	assert.Equal(t, string(mcp.CacheScopePrivate), result["cacheScope"])

	assert.Equal(t, "be helpful", result["instructions"])
}

func TestModernProtocol_NoSessionID(t *testing.T) {
	srv := newModernTestServer(t)

	resp := postModern(t, srv.URL, mcp.MethodServerDiscover, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// Protocol version 2026-07-28 retired the session header: the server must
	// neither mint nor echo one.
	assert.Empty(t, resp.Header.Get(mcp.HeaderSessionID))
}

// A negative ttlMs is not a value the spec allows (Utilities.md row 24); a
// server configured with one advertises 0, immediately stale.
func TestModernProtocol_NegativeCacheTTLIsClampedToZero(t *testing.T) {
	srv := newModernTestServer(t, WithCacheHints(-5, mcp.CacheScopePrivate))

	resp := postModern(t, srv.URL, mcp.MethodToolsList, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	result := decodeJSONRPC(t, resp)["result"].(map[string]any)
	assert.Equal(t, float64(0), result["ttlMs"])
}

func TestModernProtocol_ToolsListIsCacheable(t *testing.T) {
	srv := newModernTestServer(t, WithCacheHints(60000, mcp.CacheScopePrivate))

	resp := postModern(t, srv.URL, mcp.MethodToolsList, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	result := decodeJSONRPC(t, resp)["result"].(map[string]any)
	assert.Equal(t, float64(60000), result["ttlMs"])
	assert.Equal(t, string(mcp.CacheScopePrivate), result["cacheScope"])
	assert.Equal(t, string(mcp.ResultTypeComplete), result["resultType"])
}

func TestModernProtocol_ToolCall(t *testing.T) {
	srv := newModernTestServer(t)

	resp := postModern(t, srv.URL, mcp.MethodToolsCall, map[string]any{
		"name":      "greet",
		"arguments": map[string]any{"name": "MCP"},
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)

	result := decodeJSONRPC(t, resp)["result"].(map[string]any)
	assert.Equal(t, string(mcp.ResultTypeComplete), result["resultType"])

	content := result["content"].([]any)
	require.Len(t, content, 1)
	assert.Equal(t, "hello MCP", content[0].(map[string]any)["text"])
}

func TestModernProtocol_RemovedMethodsRejected(t *testing.T) {
	srv := newModernTestServer(t, WithLogging())

	for _, method := range []mcp.MCPMethod{
		mcp.MethodInitialize,
		mcp.MethodPing,
		mcp.MethodSetLogLevel,
	} {
		t.Run(string(method), func(t *testing.T) {
			resp := postModern(t, srv.URL, method, nil)

			// SEP-2575 maps MethodNotFound onto HTTP 404.
			assert.Equal(t, http.StatusNotFound, resp.StatusCode)

			errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
			assert.Equal(t, float64(mcp.METHOD_NOT_FOUND), errDetails["code"])
			assert.Contains(t, errDetails["message"], "removed in protocol version")
		})
	}
}

func TestModernProtocol_ModernOnlyMethodsRejectedForLegacyClients(t *testing.T) {
	// A legacy request reaches the dispatcher and is rejected on protocol
	// grounds, never on session ones: the server keeps no sessions.
	mcpServer := NewMCPServer("modern-test", "1.0.0", WithToolCapabilities(true))
	srv := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	defer srv.Close()

	for _, method := range []mcp.MCPMethod{
		mcp.MethodServerDiscover,
		mcp.MethodSubscriptionsListen,
	} {
		t.Run(string(method), func(t *testing.T) {
			body, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  method,
				"params":  map[string]any{},
			})
			require.NoError(t, err)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
			assert.Equal(t, float64(mcp.METHOD_NOT_FOUND), errDetails["code"])
			assert.Contains(t, errDetails["message"], "requires protocol version")
		})
	}
}

func TestModernProtocol_GetAndDeleteRejected(t *testing.T) {
	srv := newModernTestServer(t)

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), method, srv.URL, nil)
			require.NoError(t, err)
			req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
			// RFC 9110 requires an Allow header on 405 responses.
			assert.Equal(t, http.MethodPost, resp.Header.Get("Allow"))
		})
	}
}

func TestModernProtocol_HeaderValidation(t *testing.T) {
	srv := newModernTestServer(t)

	newRequest := func(t *testing.T, mutate func(*http.Request)) *http.Response {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  mcp.MethodToolsCall,
			"params": map[string]any{
				"name":      "greet",
				"arguments": map[string]any{},
				"_meta":     modernMeta(),
			},
		})
		require.NoError(t, err)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
		req.Header.Set(mcp.HeaderMethod, string(mcp.MethodToolsCall))
		req.Header.Set(mcp.HeaderName, "greet")
		mutate(req)

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	t.Run("missing Mcp-Method", func(t *testing.T) {
		resp := newRequest(t, func(r *http.Request) { r.Header.Del(mcp.HeaderMethod) })
		errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
		assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
	})

	t.Run("Mcp-Method disagrees with body", func(t *testing.T) {
		resp := newRequest(t, func(r *http.Request) { r.Header.Set(mcp.HeaderMethod, "tools/list") })
		errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
		assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
	})

	t.Run("Mcp-Name disagrees with body", func(t *testing.T) {
		resp := newRequest(t, func(r *http.Request) { r.Header.Set(mcp.HeaderName, "farewell") })
		errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
		assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
		data, _ := errDetails["data"].(map[string]any)
		assert.Equal(t, mcp.HeaderName, data["header"], "the error names the header, so the client can act on it")
	})

	t.Run("missing protocol version header", func(t *testing.T) {
		resp := newRequest(t, func(r *http.Request) { r.Header.Del(mcp.HeaderProtocolVersion) })
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
		assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
	})

	t.Run("Last-Event-ID is refused", func(t *testing.T) {
		resp := newRequest(t, func(r *http.Request) { r.Header.Set(mcp.HeaderLastEventID, "42") })
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
		assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
	})

	// The header goes on the wire as the client spelled it; the server finds
	// it all the same.
	t.Run("Last-Event-ID in lower case is refused", func(t *testing.T) {
		resp := newRequest(t, func(r *http.Request) { r.Header["last-event-id"] = []string{"42"} })
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
		assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
	})
}

// The Last-Event-ID key is canonical, so looking it up costs no allocation.
func TestHeaderKeyLastEventIDIsCanonical(t *testing.T) {
	assert.Equal(t, http.CanonicalHeaderKey(mcp.HeaderLastEventID), headerKeyLastEventID)
}

// A request missing a required _meta field is malformed, and over HTTP it is
// refused with 400 Bad Request and Invalid params.
func TestModernProtocol_ClientCapabilitiesRequired(t *testing.T) {
	srv := newModernTestServer(t)

	tests := []struct {
		name         string
		capabilities any
	}{
		{name: "missing"},
		{name: "not an object", capabilities: "all"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta := modernMeta()
			delete(meta, mcp.MetaKeyClientCapabilities)
			if tt.capabilities != nil {
				meta[mcp.MetaKeyClientCapabilities] = tt.capabilities
			}

			resp := postModernWithMeta(t, srv.URL, mcp.MethodToolsList, nil, meta)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
			assert.Equal(t, float64(mcp.INVALID_PARAMS), errDetails["code"])
		})
	}
}

func TestModernProtocol_UnsupportedVersionNegotiation(t *testing.T) {
	mcpServer := NewMCPServer("modern-test", "1.0.0", WithToolCapabilities(true))
	// A deployment that depends on protocol-level session state pins itself to
	// the legacy revisions.
	streamable := NewStreamableHTTPServer(mcpServer,
		WithStreamableHTTPProtocolVersions(mcp.LegacyProtocolVersions()...))
	srv := httptest.NewServer(streamable)
	defer srv.Close()

	resp := postModern(t, srv.URL, mcp.MethodToolsList, nil)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	errDetails := decodeJSONRPC(t, resp)["error"].(map[string]any)
	assert.Equal(t, float64(mcp.UNSUPPORTED_PROTOCOL_VERSION), errDetails["code"])

	data := errDetails["data"].(map[string]any)
	assert.Equal(t, mcp.ProtocolVersion20260728, data["requested"])

	supported := data["supported"].([]any)
	assert.Equal(t, mcp.LATEST_LEGACY_PROTOCOL_VERSION, supported[0])
	assert.NotContains(t, supported, mcp.ProtocolVersion20260728)
}

// postVersioned posts a JSON-RPC request of method whose _meta names
// metaVersion, with headerVersion in the protocol version header when it is
// set, and answers the status, the decoded body and the body as sent.
func postVersioned(t *testing.T, url string, method mcp.MCPMethod, metaVersion, headerVersion string) (int, map[string]any, string) {
	t.Helper()
	meta := modernMeta()
	meta[mcp.MetaKeyProtocolVersion] = metaVersion
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": map[string]any{"_meta": meta}})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderMethod, string(method))
	if headerVersion != "" {
		req.Header.Set(mcp.HeaderProtocolVersion, headerVersion)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var message map[string]any
	_ = json.Unmarshal(raw, &message)
	return resp.StatusCode, message, string(raw)
}

// A version no revision has, named in _meta and in the header alike, is
// answered with -32022 and the versions the server supports (Lifecycle.md
// row 2), wherever it sorts.
func TestModernProtocol_AnUnknownVersionNamedTwiceIsUnsupported(t *testing.T) {
	srv := newModernTestServer(t)
	for _, version := range []string{"v999.0.0", "invalid", "2026-99-99", "1.0.0", "2025-99-99", "0"} {
		t.Run(version, func(t *testing.T) {
			status, message, raw := postVersioned(t, srv.URL, mcp.MethodServerDiscover, version, version)
			require.Equal(t, http.StatusBadRequest, status, "%s", raw)
			errDetails, _ := message["error"].(map[string]any)
			require.NotNil(t, errDetails, "%s", raw)
			assert.Equal(t, float64(mcp.UNSUPPORTED_PROTOCOL_VERSION), errDetails["code"], "%s", raw)
			data, _ := errDetails["data"].(map[string]any)
			assert.Equal(t, version, data["requested"], "%s", raw)
			assert.Contains(t, data["supported"], mcp.ProtocolVersion20260728, "%s", raw)
		})
	}
}

// Only a client on 2026-07-28 or later names a version in _meta, so one no
// revision has is never served as a legacy request, wherever it sorts: over
// HTTP it is a header mismatch (-32020) unless the header names it too, and on
// HandleMessage it is unsupported (-32022). A known legacy version there is
// still served.
func TestModernProtocol_AnUnknownMetaVersionIsNeverServed(t *testing.T) {
	mcpServer := NewMCPServer("modern-test", "1.0.0", WithToolCapabilities(true))
	mcpServer.AddTool(mcp.NewTool("t"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ran"), nil
	})
	srv := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	t.Cleanup(srv.Close)

	for _, version := range []string{"1.0.0", "2025-99-99", "2024-13-01", "0", "invalid", "v999.0.0"} {
		for _, header := range []string{"", mcp.ProtocolVersion20251125, mcp.ProtocolVersion20260728} {
			t.Run(version+"/header="+header, func(t *testing.T) {
				status, message, raw := postVersioned(t, srv.URL, mcp.MethodToolsList, version, header)
				errDetails, _ := message["error"].(map[string]any)
				require.NotNil(t, errDetails, "served: %d %s", status, raw)
				assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"], "%s", raw)
				assert.Equal(t, http.StatusBadRequest, status, "%s", raw)
			})
		}
		t.Run(version+"/HandleMessage", func(t *testing.T) {
			meta := modernMeta()
			meta[mcp.MetaKeyProtocolVersion] = version
			body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": mcp.MethodToolsList, "params": map[string]any{"_meta": meta}})
			require.NoError(t, err)
			response := mcpServer.HandleMessage(t.Context(), body)
			out, _ := json.Marshal(response)
			refusal, ok := response.(mcp.JSONRPCError)
			require.True(t, ok, "served: %s", out)
			assert.Equal(t, mcp.UNSUPPORTED_PROTOCOL_VERSION, refusal.Error.Code, "%s", out)
		})
	}

	for _, version := range mcp.LegacyProtocolVersions() {
		t.Run("known "+version, func(t *testing.T) {
			status, message, raw := postVersioned(t, srv.URL, mcp.MethodToolsList, version, "")
			require.Equal(t, http.StatusOK, status, "%s", raw)
			assert.Contains(t, message, "result", "%s", raw)
		})
	}
}

// On HandleMessage, as over HTTP, a version no revision has is refused as
// unsupported (-32022, Lifecycle.md row 2) before the rest of _meta is
// checked: a request that also lacks its capabilities, or sends a field of
// the wrong shape, learns the versions it can use rather than a -32602.
func TestModernProtocol_AnUnknownVersionIsUnsupportedBeforeItsFieldsAreChecked(t *testing.T) {
	mcpServer := NewMCPServer("modern-test", "1.0.0", WithToolCapabilities(true))
	fields := map[string]map[string]any{
		"no capabilities":            {},
		"capabilities not an object": {mcp.MetaKeyClientCapabilities: "none"},
		"an invalid log level":       {mcp.MetaKeyClientCapabilities: map[string]any{}, mcp.MetaKeyLogLevel: "loud"},
	}
	for _, version := range []string{"1.0.0", "2025-99-99", "2099-01-01"} {
		for name, meta := range fields {
			t.Run(version+"/"+name, func(t *testing.T) {
				meta := maps.Clone(meta)
				meta[mcp.MetaKeyProtocolVersion] = version
				body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": mcp.MethodToolsList, "params": map[string]any{"_meta": meta}})
				require.NoError(t, err)
				response := mcpServer.HandleMessage(t.Context(), body)
				out, _ := json.Marshal(response)
				refusal, ok := response.(mcp.JSONRPCError)
				require.True(t, ok, "served: %s", out)
				assert.Equal(t, mcp.UNSUPPORTED_PROTOCOL_VERSION, refusal.Error.Code, "%s", out)
				assert.Contains(t, string(out), `"requested":"`+version+`"`)
			})
		}
	}
}

func TestModernProtocol_LegacyClientsUnaffected(t *testing.T) {
	srv := newModernTestServer(t)

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  mcp.MethodInitialize,
		"params": map[string]any{
			"protocolVersion": mcp.LATEST_LEGACY_PROTOCOL_VERSION,
			"clientInfo":      map[string]any{"name": "legacy", "version": "1.0.0"},
			"capabilities":    map[string]any{},
		},
	})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	result := decodeJSONRPC(t, resp)["result"].(map[string]any)

	// The handshake still works and still negotiates a legacy version; no
	// session is minted, since the server keeps none.
	assert.Equal(t, mcp.LATEST_LEGACY_PROTOCOL_VERSION, result["protocolVersion"])
	assert.Empty(t, resp.Header.Get(mcp.HeaderSessionID))

	// Legacy responses are untouched: no resultType, no server identity.
	assert.NotContains(t, result, "resultType")
	assert.NotContains(t, result, "ttlMs")
}

func TestModernProtocol_ForwarderDoesNotOutliveTheRequest(t *testing.T) {
	// The notification forwarder must be stopped when the request ends: a
	// forwarder that outlives its request leaks a goroutine and races the
	// final response write.
	mcpServer := NewMCPServer("modern-test", "1.0.0",
		WithToolCapabilities(true),
		WithLogging(),
	)
	mcpServer.AddTool(
		mcp.NewTool("notify"),
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			server := ServerFromContext(ctx)
			_ = server.SendNotificationToClient(ctx, "notifications/progress", map[string]any{
				"progress": 1,
			})
			return mcp.NewToolResultText("notified"), nil
		},
	)

	httpServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	defer httpServer.Close()

	before := runtime.NumGoroutine()

	const requests = 25
	for range requests {
		resp := postModern(t, httpServer.URL, mcp.MethodToolsCall, map[string]any{
			"name":      "notify",
			"arguments": map[string]any{},
		})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	// Each stranded forwarder blocks forever on its own request's channels, so
	// a leak shows up as a goroutine count that scales with the request count.
	var after int
	for range 20 {
		time.Sleep(100 * time.Millisecond)
		after = runtime.NumGoroutine()
		if after-before < requests/2 {
			break
		}
	}

	assert.Less(t, after-before, requests/2,
		"notification forwarders outlived their requests: %d goroutines before, %d after %d requests",
		before, after, requests)
}

// listenMessage is a notification read off a subscriptions/listen stream.
type listenMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		Meta map[string]any `json:"_meta"`
	} `json:"params"`
	Result *struct {
		Meta map[string]any `json:"_meta"`
	} `json:"result"`
}

// openListenStream opens a modern subscriptions/listen stream with the given
// request ID and notification filter, and returns the notifications it
// delivers. The stream closes when ctx is cancelled.
func openListenStream(ctx context.Context, t *testing.T, url string, id int, notifications map[string]any) <-chan listenMessage {
	t.Helper()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  mcp.MethodSubscriptionsListen,
		"params": map[string]any{
			"notifications": notifications,
			"_meta":         modernMeta(),
		},
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	req.Header.Set(mcp.HeaderMethod, string(mcp.MethodSubscriptionsListen))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })

	messages := make(chan listenMessage, 8)
	go func() {
		defer close(messages)
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			data, ok := strings.CutPrefix(scanner.Text(), "data: ")
			if !ok {
				continue
			}
			var message listenMessage
			if json.Unmarshal([]byte(data), &message) == nil {
				messages <- message
			}
		}
	}()
	return messages
}

func nextListenMessage(t *testing.T, messages <-chan listenMessage) listenMessage {
	t.Helper()
	select {
	case message := <-messages:
		return message
	case <-time.After(5 * time.Second):
		t.Fatal("nothing arrived on the subscription stream")
		return listenMessage{}
	}
}

// A modern client receives the notifications the server broadcasts, such as
// notifications/tools/list_changed, on a subscriptions/listen stream: only the
// types it opted in to, each tagged with the stream's subscription ID. The
// stream's session is reachable by broadcasts while the stream is open, and it
// is not registered as a client session.
func TestModernProtocol_ListenStreamReceivesListChanged(t *testing.T) {
	var registered atomic.Int32
	hooks := &Hooks{}
	hooks.AddOnRegisterSession(func(context.Context, ClientSession) { registered.Add(1) })
	mcpServer := NewMCPServer("modern-test", "1.0.0",
		WithToolCapabilities(true),
		WithPromptCapabilities(true),
		WithHooks(hooks),
	)
	httpServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	defer httpServer.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	everything := openListenStream(ctx, t, httpServer.URL, 7,
		map[string]any{"toolsListChanged": true, "promptsListChanged": true})
	promptsOnly := openListenStream(ctx, t, httpServer.URL, 8,
		map[string]any{"promptsListChanged": true})

	for stream, id := range map[<-chan listenMessage]float64{everything: 7, promptsOnly: 8} {
		ack := nextListenMessage(t, stream)
		require.Equal(t, mcp.MethodNotificationSubscriptionsAcknowledged, ack.Method)
		require.Equal(t, id, ack.Params.Meta[mcp.MetaKeySubscriptionID])
	}

	mcpServer.SendNotificationToAllClients("notifications/custom", nil)
	mcpServer.AddTool(mcp.NewTool("added"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("added"), nil
	})
	mcpServer.AddPrompt(mcp.NewPrompt("added"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return mcp.NewGetPromptResult("added", nil), nil
	})

	// Broadcasts arrive in order, so a type the stream did not ask for would
	// show up before the ones it did.
	toolsChanged := nextListenMessage(t, everything)
	assert.Equal(t, mcp.MethodNotificationToolsListChanged, toolsChanged.Method)
	assert.Equal(t, float64(7), toolsChanged.Params.Meta[mcp.MetaKeySubscriptionID])
	promptsChanged := nextListenMessage(t, everything)
	assert.Equal(t, mcp.MethodNotificationPromptsListChanged, promptsChanged.Method)
	assert.Equal(t, float64(7), promptsChanged.Params.Meta[mcp.MetaKeySubscriptionID])

	onlyPrompts := nextListenMessage(t, promptsOnly)
	assert.Equal(t, mcp.MethodNotificationPromptsListChanged, onlyPrompts.Method)
	assert.Equal(t, float64(8), onlyPrompts.Params.Meta[mcp.MetaKeySubscriptionID])

	cancel()
	assert.Eventually(t, func() bool {
		listening := 0
		mcpServer.listenSessions.Range(func(any, any) bool {
			listening++
			return true
		})
		return listening == 0
	}, 5*time.Second, 10*time.Millisecond, "a subscription stream stayed reachable after it closed")

	assert.Zero(t, registered.Load(), "a subscription stream registered a client session")
	mcpServer.sessions.Range(func(key, _ any) bool {
		t.Errorf("unexpected registered session %v", key)
		return true
	})
}

// A listen stream's session receives no broadcast before subscriptions/listen
// has recorded what the client asked for, nor after it is cleared.
func TestStreamableHTTPSessionListenStreamIsFilteredThroughout(t *testing.T) {
	session := newStreamableHttpSession()
	assert.True(t, subscriptionAllowsNotification(session, mcp.MethodNotificationToolsListChanged),
		"a session that serves no subscription stream is unfiltered")

	session.serveSubscriptionStream()
	assert.False(t, subscriptionAllowsNotification(session, mcp.MethodNotificationToolsListChanged))

	session.SetSubscriptionFilter(mcp.SubscriptionFilter{ToolsListChanged: true})
	assert.True(t, subscriptionAllowsNotification(session, mcp.MethodNotificationToolsListChanged))
	assert.False(t, subscriptionAllowsNotification(session, mcp.MethodNotificationPromptsListChanged))

	session.SetSubscriptionFilter(mcp.SubscriptionFilter{})
	assert.False(t, subscriptionAllowsNotification(session, mcp.MethodNotificationToolsListChanged))
}

// A subscriptions/listen sent as a notification has no ID to tag the stream
// with, so it is not served as one.
func TestModernProtocol_ListenWithoutIDIsNotAStream(t *testing.T) {
	mcpServer := NewMCPServer("modern-test", "1.0.0", WithToolCapabilities(true))
	httpServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
	defer httpServer.Close()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  mcp.MethodSubscriptionsListen,
		"params": map[string]any{
			"notifications": map[string]any{"toolsListChanged": true},
			"_meta":         modernMeta(),
		},
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	req.Header.Set(mcp.HeaderMethod, string(mcp.MethodSubscriptionsListen))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	mcpServer.listenSessions.Range(func(key, _ any) bool {
		t.Errorf("unexpected subscription stream %v", key)
		return true
	})
}

// hiddenFlusherWriter wraps a ResponseWriter as ordinary middleware does,
// embedding it without re-exposing http.Flusher or an Unwrap method.
type hiddenFlusherWriter struct {
	http.ResponseWriter
}

// A subscriptions/listen whose response cannot stream is refused at once with a
// JSON-RPC error, as GET is refused with 405, rather than held open with
// nothing ever written to it.
func TestModernProtocol_ListenWithoutStreamingIsRefused(t *testing.T) {
	mcpServer := NewMCPServer("modern-test", "1.0.0", WithToolCapabilities(true))
	handler := NewStreamableHTTPServer(mcpServer)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(&hiddenFlusherWriter{ResponseWriter: w}, r)
	}))
	defer httpServer.Close()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  mcp.MethodSubscriptionsListen,
		"params": map[string]any{
			"notifications": map[string]any{"toolsListChanged": true},
			"_meta":         modernMeta(),
		},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpServer.URL, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	req.Header.Set(mcp.HeaderMethod, string(mcp.MethodSubscriptionsListen))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err, "a listen through a writer that cannot stream got no answer")
	defer resp.Body.Close()

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	var message mcp.JSONRPCError
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&message))
	assert.Equal(t, mcp.NewRequestId(int64(2)), message.ID)
	assert.Equal(t, mcp.INTERNAL_ERROR, message.Error.Code)
	mcpServer.listenSessions.Range(func(key, _ any) bool {
		t.Errorf("a refused listen left subscription stream %v reachable", key)
		return true
	})
}

// legacyInitialize performs the legacy handshake, which the server answers
// for real but with no session.
func legacyInitialize(t *testing.T, url string) {
	t.Helper()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  mcp.MethodInitialize,
		"params": map[string]any{
			"protocolVersion": mcp.LATEST_LEGACY_PROTOCOL_VERSION,
			"clientInfo":      map[string]any{"name": "legacy", "version": "1.0.0"},
			"capabilities":    map[string]any{},
		},
	})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Empty(t, resp.Header.Get(mcp.HeaderSessionID), "the server keeps no sessions")
}

func TestClientToServerResponsesByProtocolEra(t *testing.T) {
	// A POST carrying an id plus a result or an error is a client-to-server
	// response. On 2026-07-28 the server sends no requests, so nothing awaits
	// one: a modern response is input the server cannot accept, refused with
	// 400 and an error that names no request (rule 4); a legacy response is
	// accepted and dropped, as the handshake-era transport rules require.
	tests := []struct {
		name string
		// protocolVersion is sent in the Mcp-Protocol-Version header.
		protocolVersion string
		// errorForm sends an error response instead of a result.
		errorForm bool
		// emptyResult sends an empty result, as a ping's answer.
		emptyResult bool
		// nullResult sends a null result.
		nullResult bool
		wantStatus int
	}{
		{
			name:            "a modern response is rejected",
			protocolVersion: mcp.ProtocolVersion20260728,
			wantStatus:      http.StatusBadRequest,
		},
		{
			name:            "a modern empty response is rejected",
			protocolVersion: mcp.ProtocolVersion20260728,
			emptyResult:     true,
			wantStatus:      http.StatusBadRequest,
		},
		{
			name:            "a modern null result is rejected",
			protocolVersion: mcp.ProtocolVersion20260728,
			nullResult:      true,
			wantStatus:      http.StatusBadRequest,
		},
		{
			name:            "a modern error response is rejected",
			protocolVersion: mcp.ProtocolVersion20260728,
			errorForm:       true,
			wantStatus:      http.StatusBadRequest,
		},
		{
			name:       "a legacy response is accepted and dropped",
			wantStatus: http.StatusAccepted,
		},
		{
			name:       "a legacy error response is accepted and dropped",
			errorForm:  true,
			wantStatus: http.StatusAccepted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mcpServer := NewMCPServer("modern-test", "1.0.0", WithToolCapabilities(true))
			httpServer := httptest.NewServer(NewStreamableHTTPServer(mcpServer))
			defer httpServer.Close()
			legacyInitialize(t, httpServer.URL)

			response := map[string]any{"jsonrpc": "2.0", "id": 42, "result": map[string]any{"action": "accept"}}
			if tt.emptyResult {
				response["result"] = map[string]any{}
			}
			if tt.nullResult {
				response["result"] = nil
			}
			if tt.errorForm {
				delete(response, "result")
				response["error"] = map[string]any{"code": mcp.METHOD_NOT_FOUND, "message": "Method not found"}
			}
			body, err := json.Marshal(response)
			require.NoError(t, err)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL, bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			if tt.protocolVersion != "" {
				req.Header.Set(mcp.HeaderProtocolVersion, tt.protocolVersion)
			}

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			payload, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, resp.StatusCode, "body: %s", payload)

			if tt.wantStatus != http.StatusBadRequest {
				return
			}
			var message map[string]any
			require.NoError(t, json.Unmarshal(payload, &message))
			errDetails := message["error"].(map[string]any)
			assert.Equal(t, float64(mcp.INVALID_REQUEST), errDetails["code"])
			assert.Nil(t, message["id"], "the refusal names no request")
		})
	}
}
