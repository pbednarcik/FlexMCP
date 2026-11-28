package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A Streamable HTTP POST whose JSON-RPC members are named only by case or
// Unicode folding, or one named twice, is refused before any of the
// transport's own checks, as the core refuses it: with -32600 and the id as
// the client spelled it under its exact name, or null when there is no such
// id or it was sent twice (JSON-RPC 2.0 section 5.1), never an id
// encoding/json folded in. A body that is JSON but no message is refused as
// before, under the exact id too.
func TestStreamableHTTPRefusalsEchoTheIDByItsExactName(t *testing.T) {
	var calls atomic.Int64
	srv := NewMCPServer("t", "1.0.0", WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("echo"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		calls.Add(1)
		return mcp.NewToolResultText("ran"), nil
	})
	handler := NewStreamableHTTPServer(srv)
	meta := `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},` +
		`"io.modelcontextprotocol/clientCapabilities":{}}`
	for _, tc := range []struct {
		name, body string
		id         string // the answered id, as JSON
		message    string
	}{
		{"an id in another case alone", `{"Id":""}`, `null`, `Invalid request: member "Id" is not the defined name "id"`},
		{"an id in another case beside jsonrpc", `{"jsonrpc":"2.0","Id":"x"}`, `null`, `Invalid request: member "Id" is not the defined name "id"`},
		{"a call with its id in another case", `{"jsonrpc":"2.0","iD":"x","method":"tools/call","params":{"name":"echo",` + meta + `}}`,
			`null`, `Invalid request: member "iD" is not the defined name "id"`},
		{"a call with its id and one in another case", `{"jsonrpc":"2.0","id":1,"Id":2,"method":"tools/call","params":{"name":"echo",` + meta + `}}`,
			`1`, `Invalid request: member "Id" is not the defined name "id"`},
		{"a call with its id sent twice", `{"jsonrpc":"2.0","id":1,"id":2,"method":"tools/call","params":{"name":"echo",` + meta + `}}`,
			`null`, `Invalid request: duplicate member "id"`},
		{"a call with an invalid id in another case", `{"jsonrpc":"2.0","id":1,"Id":{},"method":"tools/call","params":{"name":"echo",` + meta + `}}`,
			`1`, `Invalid request: member "Id" is not the defined name "id"`},
		{"JSON that is no message, its id in another case", `{"jsonrpc":"2.0","ID":7,"method":5}`, `null`, `request body is not a JSON-RPC message`},
		{"JSON that is no message, its id exact", `{"jsonrpc":"2.0","id":7,"method":5}`, `7`, `request body is not a JSON-RPC message`},
	} {
		for _, modern := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s modern=%v", tc.name, modern), func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				if modern {
					req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
					req.Header.Set(mcp.HeaderMethod, "tools/call")
					req.Header.Set(mcp.HeaderName, "echo")
				}
				req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey,
					&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}))
				rec := httptest.NewRecorder()
				calls.Store(0)
				handler.ServeHTTP(rec, req)
				assert.Zero(t, calls.Load(), "the tool ran")
				assert.Equal(t, http.StatusBadRequest, rec.Code, "%s", rec.Body.String())
				var answer struct {
					ID    json.RawMessage `json:"id"`
					Error struct {
						Code    int    `json:"code"`
						Message string `json:"message"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer), "%q", rec.Body.String())
				assert.Equal(t, tc.id, string(answer.ID), "%s", rec.Body.String())
				assert.Equal(t, mcp.INVALID_REQUEST, answer.Error.Code, "%s", rec.Body.String())
				assert.Equal(t, tc.message, answer.Error.Message)
			})
		}
	}
}

// A response so named is never answered by the core, so the transport's own
// refusal of it stands, under the id spelled as defined: here a version this
// server does not serve, refused with -32022 and a null id.
func TestStreamableHTTPRefusalOfAMisnamedResponseEchoesNoFoldedID(t *testing.T) {
	handler := NewStreamableHTTPServer(NewMCPServer("t", "1.0.0"))
	for body, want := range map[string]string{
		`{"jsonrpc":"2.0","Id":"x","result":{}}`: `null`,
		`{"jsonrpc":"2.0","id":"x","result":{}}`: `"x"`,
	} {
		req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(mcp.HeaderProtocolVersion, "2025-01-01")
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey,
			&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var answer struct {
			ID    json.RawMessage `json:"id"`
			Error struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer), "%s: %q", body, rec.Body.String())
		assert.Equal(t, mcp.UNSUPPORTED_PROTOCOL_VERSION, answer.Error.Code, "%s: %s", body, rec.Body.String())
		assert.Equal(t, want, string(answer.ID), "%s: %s", body, rec.Body.String())
	}
}

// A notification so named goes on past the transport, which answers no
// notification, and the core drops it: the transport's own check of the names
// never stands in for the core's when it found them wrong.
func TestStreamableHTTPMisnamedNotificationIsDropped(t *testing.T) {
	var ran atomic.Int64
	srv := NewMCPServer("t", "1.0.0")
	srv.AddNotificationHandler("notifications/custom", func(context.Context, mcp.JSONRPCNotification) { ran.Add(1) })
	handler := NewStreamableHTTPServer(srv)
	for _, body := range []string{
		`{"JSONRPC":"2.0","method":"notifications/custom"}`,
		`{"jsonrpc":"2.0","method":"notifications/custom","Params":{}}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey,
			&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}))
		rec := httptest.NewRecorder()
		ran.Store(0)
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusAccepted, rec.Code, "%s: %s", body, rec.Body.String())
		assert.Zero(t, ran.Load(), "%s: the handler ran", body)
	}
}

// The core's own refusal of JSON that is no message repeats the id only
// under its exact name, as a refusal of its member names does.
func TestReadErrorEchoesTheIDByItsExactName(t *testing.T) {
	srv := NewMCPServer("t", "1.0.0")
	for body, want := range map[string]string{
		`{"jsonrpc":"2.0","ID":7,"method":5}`: `null`,
		`{"jsonrpc":"2.0","id":7,"method":5}`: `7`,
	} {
		out, err := json.Marshal(srv.HandleMessage(t.Context(), json.RawMessage(body)))
		require.NoError(t, err)
		var answer struct {
			ID json.RawMessage `json:"id"`
		}
		require.NoError(t, json.Unmarshal(out, &answer))
		assert.Equal(t, want, string(answer.ID), "%s answered %s", body, out)
	}
}
