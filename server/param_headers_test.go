package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newHeaderToolServer serves a tool whose region parameter is annotated to
// travel in an HTTP header, so gateways can route on it without parsing the
// body (SEP-2243).
//
// It is stateless so that legacy requests, which carry no session ID, reach
// the dispatcher rather than being turned away by session validation.
func newHeaderToolServer(t *testing.T) *httptest.Server {
	t.Helper()

	srv := NewMCPServer("header-test", "1.0.0", WithToolCapabilities(true))
	srv.AddTool(
		mcp.NewToolWithRawSchema("query", "runs a query", json.RawMessage(`{
			"type": "object",
			"properties": {
				"sql":    { "type": "string" },
				"region": { "type": "string", "x-mcp-header": "Region" }
			}
		}`)),
		func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ran in " + request.GetString("region", "")), nil
		},
	)

	httpServer := httptest.NewServer(NewStreamableHTTPServer(srv))
	t.Cleanup(httpServer.Close)
	return httpServer
}

// postWithHeaders sends a modern tools/call request with caller-controlled
// headers.
func postWithHeaders(
	t *testing.T,
	url string,
	arguments map[string]any,
	headers map[string]string,
) *http.Response {
	t.Helper()

	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  mcp.MethodToolsCall,
		"params": map[string]any{
			"name":      "query",
			"arguments": arguments,
			"_meta":     modernMeta(),
		},
	})
	require.NoError(t, err)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	request.Header.Set(mcp.HeaderMethod, string(mcp.MethodToolsCall))
	request.Header.Set(mcp.HeaderName, "query")
	for name, value := range headers {
		request.Header.Set(name, value)
	}

	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

func TestParamHeaders_MirroredValueIsAccepted(t *testing.T) {
	srv := newHeaderToolServer(t)

	response := postWithHeaders(t,
		srv.URL,
		map[string]any{"sql": "select 1", "region": "us-east-1"},
		map[string]string{mcp.HeaderParamPrefix + "Region": "us-east-1"},
	)
	require.Equal(t, http.StatusOK, response.StatusCode)

	result := decodeJSONRPC(t, response)["result"].(map[string]any)
	content := result["content"].([]any)
	assert.Equal(t, "ran in us-east-1", content[0].(map[string]any)["text"])
}

// An empty string argument is mirrored as a header with an empty value, which
// is what GenerateParamHeaders produces for it. The header is present, so the
// call must go through rather than be refused as missing it.
func TestParamHeaders_EmptyValueIsAccepted(t *testing.T) {
	srv := newHeaderToolServer(t)

	response := postWithHeaders(t,
		srv.URL,
		map[string]any{"sql": "select 1", "region": ""},
		map[string]string{mcp.HeaderParamPrefix + "Region": ""},
	)
	require.Equal(t, http.StatusOK, response.StatusCode)

	result := decodeJSONRPC(t, response)["result"].(map[string]any)
	content := result["content"].([]any)
	assert.Equal(t, "ran in ", content[0].(map[string]any)["text"])
}

// Without the header, an empty string argument is still unmatched.
func TestParamHeaders_EmptyValueWithoutHeaderIsRejected(t *testing.T) {
	srv := newHeaderToolServer(t)

	response := postWithHeaders(t, srv.URL, map[string]any{"region": ""}, nil)

	errDetails := decodeJSONRPC(t, response)["error"].(map[string]any)
	assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
}

func TestParamHeaders_MismatchIsRejected(t *testing.T) {
	srv := newHeaderToolServer(t)

	// A gateway routing on the header would send this request somewhere the
	// body does not agree with, so the server refuses it.
	response := postWithHeaders(t,
		srv.URL,
		map[string]any{"region": "us-east-1"},
		map[string]string{mcp.HeaderParamPrefix + "Region": "eu-west-1"},
	)

	errDetails := decodeJSONRPC(t, response)["error"].(map[string]any)
	assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
}

func TestParamHeaders_MissingHeaderIsRejected(t *testing.T) {
	srv := newHeaderToolServer(t)

	response := postWithHeaders(t,
		srv.URL,
		map[string]any{"region": "us-east-1"},
		nil,
	)

	errDetails := decodeJSONRPC(t, response)["error"].(map[string]any)
	assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
}

func TestParamHeaders_AbsentParameterNeedsNoHeader(t *testing.T) {
	srv := newHeaderToolServer(t)

	response := postWithHeaders(t, srv.URL, map[string]any{"sql": "select 1"}, nil)
	require.Equal(t, http.StatusOK, response.StatusCode)
	assert.Contains(t, decodeJSONRPC(t, response), "result")
}

// Without an arguments object every bound parameter is absent, so a header
// with a value is a mismatch, as it is beside an object without the parameter:
// a gateway routing on the header would send the call where its body does not
// (Transports.md rows 34 and 36). The walk of the message and the decoding
// check it leaves the messages it cannot settle to are both held to it. The
// header is checked before the decode, so arguments that are not an object
// are refused for the header beside one, and as invalid params without it.
func TestParamHeaders_HeaderWithoutArgumentsIsRejected(t *testing.T) {
	srv := newHeaderToolServer(t)
	meta, err := json.Marshal(modernMeta())
	require.NoError(t, err)
	tool := headerQueryTool()
	bindings := keepHeaderBindings(&tool)
	region := map[string]string{mcp.HeaderParamPrefix + "Region": "eu-west-1"}

	for _, tc := range []struct {
		name, params string
		settles      bool
		// invalid is set when the call is invalid params without the header.
		invalid bool
	}{
		{"arguments omitted", `{"name":"query","_meta":` + string(meta) + `}`, true, false},
		{"arguments null", `{"name":"query","arguments":null,"_meta":` + string(meta) + `}`, true, false},
		{"arguments a string", `{"name":"query","arguments":"eu-west-1","_meta":` + string(meta) + `}`, true, true},
		// The walk leaves invalid UTF-8 to json.Unmarshal, which replaces it.
		{"arguments omitted, invalid UTF-8 beside them", "{\"name\":\"query\",\"note\":\"\xff\",\"_meta\":" + string(meta) + "}", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":` + tc.params + `}`)
			require.Equal(t, tc.settles, walkSettles(headerWalkHeaders(map[string][]string{"Region": {"eu-west-1"}}), bindings, body),
				"whether the walk settles the message")

			response := postRawWithHeaders(t, srv.URL, body, region)
			assert.Equal(t, http.StatusBadRequest, response.StatusCode)
			message := decodeJSONRPC(t, response)
			require.Contains(t, message, "error", "served: %v", message)
			assert.Equal(t, float64(mcp.HEADER_MISMATCH), message["error"].(map[string]any)["code"])

			response = postRawWithHeaders(t, srv.URL, body, nil)
			if tc.invalid {
				require.Equal(t, http.StatusBadRequest, response.StatusCode, "without the header")
				message = decodeJSONRPC(t, response)
				require.Contains(t, message, "error", "served: %v", message)
				assert.Equal(t, float64(mcp.INVALID_PARAMS), message["error"].(map[string]any)["code"])
				return
			}
			require.Equal(t, http.StatusOK, response.StatusCode, "without the header")
			assert.Contains(t, decodeJSONRPC(t, response), "result")
		})
	}
}

// A property whose schema is a boolean, at any depth, leaves the annotations
// beside it bound: the tool registers, and a header that disagrees with the
// body or is missing is refused.
func TestParamHeaders_BooleanSubschemaKeepsTheBinding(t *testing.T) {
	meta, err := json.Marshal(modernMeta())
	require.NoError(t, err)
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query",` +
		`"arguments":{"region":"us-east-1"},"_meta":` + string(meta) + `}}`)
	region := `"region":{"type":"string","x-mcp-header":"Region"}`
	for name, schema := range map[string]string{
		"a true property":           `{"type":"object","properties":{` + region + `,"extra":true}}`,
		"a false property":          `{"type":"object","properties":{"never":false,` + region + `}}`,
		"a nested boolean property": `{"type":"object","properties":{` + region + `,"o":{"type":"object","properties":{"b":true}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := NewMCPServer("header-test", "1.0.0", WithToolCapabilities(true))
			require.NotPanics(t, func() {
				srv.AddTool(mcp.NewToolWithRawSchema("query", "runs a query", json.RawMessage(schema)),
					func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return mcp.NewToolResultText("ran in " + request.GetString("region", "")), nil
					})
			}, "registration")
			httpServer := httptest.NewServer(NewStreamableHTTPServer(srv))
			t.Cleanup(httpServer.Close)

			for what, headers := range map[string]map[string]string{
				"a mismatching header": {mcp.HeaderParamPrefix + "Region": "eu-west-1"},
				"a missing header":     nil,
			} {
				response := postRawWithHeaders(t, httpServer.URL, body, headers)
				assert.Equal(t, http.StatusBadRequest, response.StatusCode, what)
				message := decodeJSONRPC(t, response)
				require.Contains(t, message, "error", "%s served: %v", what, message)
				assert.Equal(t, float64(mcp.HEADER_MISMATCH), message["error"].(map[string]any)["code"], what)
			}
			response := postRawWithHeaders(t, httpServer.URL, body, map[string]string{mcp.HeaderParamPrefix + "Region": "us-east-1"})
			require.Equal(t, http.StatusOK, response.StatusCode, "the mirrored header")
			assert.Contains(t, decodeJSONRPC(t, response), "result")
		})
	}
}

// Beside a boolean subschema, two annotations alike in case or one that is
// no header name bind nothing: the tool registers, and a call carrying the
// headers a client generates for it, none, is served however often it is
// sent, the walk's map order whatever it is.
func TestParamHeaders_InvalidAnnotationBesideABooleanBindsNothing(t *testing.T) {
	meta, err := json.Marshal(modernMeta())
	require.NoError(t, err)
	for name, schema := range map[string]string{
		"two names alike in case": `{"type":"object","properties":{"extra":true,` +
			`"a":{"type":"string","x-mcp-header":"Region"},"b":{"type":"string","x-mcp-header":"region"}}}`,
		"a name with a space": `{"type":"object","properties":{"extra":true,"a":{"type":"string","x-mcp-header":"Re gion"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := NewMCPServer("header-test", "1.0.0", WithToolCapabilities(true))
			tool := mcp.NewToolWithRawSchema("query", "runs a query", json.RawMessage(schema))
			srv.AddTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("ran"), nil
			})
			httpServer := httptest.NewServer(NewStreamableHTTPServer(srv))
			t.Cleanup(httpServer.Close)

			params := `{"name":"query","arguments":{"a":"x","b":"y"},"_meta":` + string(meta) + `}`
			headers := mcp.GenerateParamHeaders(&tool, json.RawMessage(params))
			require.Empty(t, headers, "the headers a client generates")
			body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":` + params + `}`)
			for range 20 {
				response := postRawWithHeaders(t, httpServer.URL, body, headers)
				require.Equal(t, http.StatusOK, response.StatusCode)
				require.Contains(t, decodeJSONRPC(t, response), "result")
			}
		})
	}
}

// postRawWithHeaders posts body, a modern tools/call of the tool query, with
// caller-controlled headers.
func postRawWithHeaders(t *testing.T, url string, body []byte, headers map[string]string) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
	request.Header.Set(mcp.HeaderMethod, string(mcp.MethodToolsCall))
	request.Header.Set(mcp.HeaderName, "query")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

func TestParamHeaders_NotCheckedForLegacyClients(t *testing.T) {
	srv := newHeaderToolServer(t)

	// The header contract was introduced in 2026-07-28; a client using an
	// earlier revision is not held to it.
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  mcp.MethodToolsCall,
		"params": map[string]any{
			"name":      "query",
			"arguments": map[string]any{"region": "us-east-1"},
		},
	})
	require.NoError(t, err)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")

	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()

	assert.Contains(t, decodeJSONRPC(t, response), "result")
}

func TestParamHeaders_InvalidAnnotationsAreRejectedAtRegistration(t *testing.T) {
	srv := NewMCPServer("header-test", "1.0.0", WithToolCapabilities(true))

	// x-mcp-header may only be applied to primitive types, so a server that
	// declares otherwise is refused rather than producing unroutable headers.
	assert.PanicsWithValue(t,
		`tool "bad" has invalid x-mcp-header annotations: property "items": `+
			`x-mcp-header can only be applied to primitive types (integer, string, boolean), got "array"`,
		func() {
			srv.AddTool(
				mcp.NewToolWithRawSchema("bad", "invalid", json.RawMessage(`{
					"type": "object",
					"properties": { "items": { "type": "array", "x-mcp-header": "Items" } }
				}`)),
				func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return nil, nil
				},
			)
		},
	)
}

// badHeaderTool declares an x-mcp-header on a non-primitive property, which
// every registration path must refuse.
func badHeaderTool() mcp.Tool {
	return mcp.NewToolWithRawSchema("bad", "invalid", json.RawMessage(`{
		"type": "object",
		"properties": { "items": { "type": "array", "x-mcp-header": "Items" } }
	}`))
}

const badHeaderToolPanic = `tool "bad" has invalid x-mcp-header annotations: property "items": ` +
	`x-mcp-header can only be applied to primitive types (integer, string, boolean), got "array"`

func TestParamHeaders_InvalidAnnotationsAreRejectedOnEveryRegistrationPath(t *testing.T) {
	noop := func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, nil
	}
	noopTask := func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
		return nil, nil
	}

	// A valid tool precedes the bad one in every batch: rejecting the batch
	// must not leave the entries validated before the failure behind.
	tests := []struct {
		name     string
		register func(srv *MCPServer)
	}{
		{
			name: "AddTools",
			register: func(srv *MCPServer) {
				srv.AddTools(
					ServerTool{Tool: mcp.NewTool("good"), Handler: noop},
					ServerTool{Tool: badHeaderTool(), Handler: noop},
				)
			},
		},
		{
			name: "SetTools",
			register: func(srv *MCPServer) {
				srv.SetTools(
					ServerTool{Tool: mcp.NewTool("good"), Handler: noop},
					ServerTool{Tool: badHeaderTool(), Handler: noop},
				)
			},
		},
		{
			name: "AddTaskTools",
			register: func(srv *MCPServer) {
				srv.AddTaskTools(
					ServerTaskTool{Tool: mcp.NewTool("good"), Handler: noopTask},
					ServerTaskTool{Tool: badHeaderTool(), Handler: noopTask},
				)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewMCPServer("header-test", "1.0.0", WithToolCapabilities(true))

			assert.PanicsWithValue(t, badHeaderToolPanic, func() { tt.register(srv) })

			assert.Empty(t, srv.ListTools())
			srv.toolsMu.RLock()
			assert.Empty(t, srv.taskTools)
			srv.toolsMu.RUnlock()
		})
	}
}

// headerQueryTool is the annotated tool newHeaderToolServer serves, for tests
// that need the registry rather than a running server.
func headerQueryTool() mcp.Tool {
	return mcp.NewToolWithRawSchema("query", "runs a query", json.RawMessage(`{
		"type": "object",
		"properties": {
			"sql":    { "type": "string" },
			"region": { "type": "string", "x-mcp-header": "Region" }
		}
	}`))
}

// TestParamHeaders_BindingsAreCachedOnEveryRegistrationPath checks that each
// way of registering a tool caches its x-mcp-header bindings, and that
// deleting or replacing tools drops their entries.
func TestParamHeaders_BindingsAreCachedOnEveryRegistrationPath(t *testing.T) {
	register := map[string]func(*MCPServer){
		"AddTool":     func(s *MCPServer) { s.AddTool(headerQueryTool(), nil) },
		"AddTools":    func(s *MCPServer) { s.AddTools(ServerTool{Tool: headerQueryTool()}) },
		"SetTools":    func(s *MCPServer) { s.SetTools(ServerTool{Tool: headerQueryTool()}) },
		"AddTaskTool": func(s *MCPServer) { s.AddTaskTool(headerQueryTool(), nil) },
	}
	for name, add := range register {
		t.Run(name, func(t *testing.T) {
			srv := NewMCPServer("header-test", "1.0.0", WithToolCapabilities(true))
			add(srv)

			bindings := srv.toolHeaderBindings["query"]
			require.Len(t, bindings, 1)
			assert.Equal(t, "Region", bindings[0].Header)
			assert.Equal(t, []string{"region"}, bindings[0].Path)
		})
	}

	t.Run("DeleteTools and SetTools drop the entry", func(t *testing.T) {
		srv := NewMCPServer("header-test", "1.0.0", WithToolCapabilities(true))
		srv.AddTool(headerQueryTool(), nil)
		srv.DeleteTools("query")
		assert.NotContains(t, srv.toolHeaderBindings, "query")

		srv.AddTool(headerQueryTool(), nil)
		srv.SetTools(ServerTool{Tool: mcp.NewTool("other")})
		assert.NotContains(t, srv.toolHeaderBindings, "query")
		assert.Contains(t, srv.toolHeaderBindings, "other")
	})
}

// TestParamHeaders_CallsValidateAgainstTheCachedBindings checks that a
// tools/call is validated against the bindings cached at registration rather
// than against the tool's schema.
func TestParamHeaders_CallsValidateAgainstTheCachedBindings(t *testing.T) {
	srv := NewMCPServer("header-test", "1.0.0", WithToolCapabilities(true))
	srv.AddTool(headerQueryTool(), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	// Blank the cached bindings: a call that re-read the schema would find the
	// annotation and refuse the mismatch below.
	srv.toolHeaderBindings["query"] = nil

	httpServer := httptest.NewServer(NewStreamableHTTPServer(srv))
	t.Cleanup(httpServer.Close)

	response := postWithHeaders(t,
		httpServer.URL,
		map[string]any{"region": "us-east-1"},
		map[string]string{mcp.HeaderParamPrefix + "Region": "eu-west-1"},
	)
	require.Equal(t, http.StatusOK, response.StatusCode)
	_, isResult := decodeJSONRPC(t, response)["result"]
	assert.True(t, isResult, "the mismatch was refused, so the call re-read the schema instead of the cache")
}

// TestParamHeaders_AMissingCacheEntryFallsBackToTheSchema checks that a
// registered tool without a cache entry is still validated, against the
// bindings in its schema.
func TestParamHeaders_AMissingCacheEntryFallsBackToTheSchema(t *testing.T) {
	srv := NewMCPServer("header-test", "1.0.0", WithToolCapabilities(true))
	srv.AddTool(headerQueryTool(), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	// A registration path that forgot the cache must not switch the check off.
	delete(srv.toolHeaderBindings, "query")

	httpServer := httptest.NewServer(NewStreamableHTTPServer(srv))
	t.Cleanup(httpServer.Close)

	response := postWithHeaders(t,
		httpServer.URL,
		map[string]any{"region": "us-east-1"},
		map[string]string{mcp.HeaderParamPrefix + "Region": "eu-west-1"},
	)
	errDetails := decodeJSONRPC(t, response)["error"].(map[string]any)
	assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
}

// An integer Mcp-Param-* header binds its body value when spelled as a JSON
// number, 16.0 and 1.6e1 included. A spelling strconv.ParseFloat alone reads
// as the same number (a sign, leading zeros, Go's hex floats and digit
// separators) is a header mismatch, refused with 400 and -32020: a gateway
// reading the header as a JSON number reads another value or none.
func TestParamHeaders_IntegerSpelledOutsideJSONIsRejected(t *testing.T) {
	srv := NewMCPServer("header-test", "1.0.0", WithToolCapabilities(true))
	srv.AddTool(
		mcp.NewToolWithRawSchema("query", "", json.RawMessage(`{"type":"object","properties":{"tenant":{"type":"integer","x-mcp-header":"Tenant"}}}`)),
		func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(fmt.Sprintf("tenant %d", request.GetInt("tenant", -1))), nil
		},
	)
	httpServer := httptest.NewServer(NewStreamableHTTPServer(srv))
	t.Cleanup(httpServer.Close)

	for _, tc := range []struct {
		value    string
		accepted bool
	}{
		{"16", true},
		{"16.0", true},
		{"1.6e1", true},
		{"0x10p0", false},
		{"0x1_0p0", false},
		{"0X10P0", false},
		{"0x8p1", false},
		{"+16", false},
		{"016", false},
		{"1_6", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			response := postWithHeaders(t, httpServer.URL,
				map[string]any{"tenant": 16},
				map[string]string{mcp.HeaderParamPrefix + "Tenant": tc.value},
			)
			message := decodeJSONRPC(t, response)
			if tc.accepted {
				require.Equal(t, http.StatusOK, response.StatusCode, "%v", message)
				content := message["result"].(map[string]any)["content"].([]any)
				assert.Equal(t, "tenant 16", content[0].(map[string]any)["text"])
				return
			}
			assert.Equal(t, http.StatusBadRequest, response.StatusCode, "%v", message)
			errDetails, ok := message["error"].(map[string]any)
			require.True(t, ok, "no error in %v", message)
			assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
		})
	}
}

// An integer Mcp-Param-* header binds when its exact value is the integer
// the call binds. A header that only rounds to it as a float64 is refused
// with 400 and -32020, even when the body spells the same inexact value: a
// gateway reading the header as an exact JSON number reads another value than
// the tool binds. So is a body that only rounds to the header's integer.
func TestParamHeaders_IntegerMatchesTheBoundValueExactly(t *testing.T) {
	srv := NewMCPServer("header-test", "1.0.0", WithToolCapabilities(true))
	srv.AddTool(
		mcp.NewToolWithRawSchema("query", "", json.RawMessage(`{"type":"object","properties":{"tenant":{"type":"integer","x-mcp-header":"Tenant"}}}`)),
		mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, arguments struct {
			Tenant int64 `json:"tenant"`
		}) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(fmt.Sprintf("tenant %d", arguments.Tenant)), nil
		}),
	)
	httpServer := httptest.NewServer(NewStreamableHTTPServer(srv))
	t.Cleanup(httpServer.Close)
	meta, err := json.Marshal(modernMeta())
	require.NoError(t, err)

	for _, tc := range []struct {
		body, header string
		bound        string // "" for a refused call
	}{
		{"16", "16", "tenant 16"},
		{"16", "16.0", "tenant 16"},
		{"16", "1.6e1", "tenant 16"},
		{"16", "160e-1", "tenant 16"},
		{"0", "-0", "tenant 0"},
		{"9007199254740991", "9007199254740991", "tenant 9007199254740991"},
		{"16", "16.000000000000001", ""},
		{"16", "15.9999999999999999", ""},
		{"16", "1.6000000000000001e1", ""},
		{"0", "1e-400", ""},
		{"0", "-1e-400", ""},
		{"9007199254740991", "9007199254740990.6", ""},
		{"16.000000000000001", "16.000000000000001", ""},
		{"16.000000000000001", "16", ""},
		{"15.9999999999999999", "16", ""},
		{"1.6000000000000001e1", "16", ""},
		{"1e-400", "0", ""},
		{"16", "0", ""},
		{"16", "16e18446744073709551616", ""},
	} {
		t.Run(tc.body+" "+tc.header, func(t *testing.T) {
			body := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":{"tenant":` +
				tc.body + `},"_meta":` + string(meta) + `}}`)
			response := postRawWithHeaders(t, httpServer.URL, body, map[string]string{mcp.HeaderParamPrefix + "Tenant": tc.header})
			message := decodeJSONRPC(t, response)
			if tc.bound != "" {
				require.Equal(t, http.StatusOK, response.StatusCode, "%v", message)
				content := message["result"].(map[string]any)["content"].([]any)
				assert.Equal(t, tc.bound, content[0].(map[string]any)["text"])
				return
			}
			assert.Equal(t, http.StatusBadRequest, response.StatusCode, "%v", message)
			errDetails, ok := message["error"].(map[string]any)
			require.True(t, ok, "no error in %v", message)
			assert.Equal(t, float64(mcp.HEADER_MISMATCH), errDetails["code"])
		})
	}
}
