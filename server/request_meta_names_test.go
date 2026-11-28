package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
)

// A modern request's protocol keys in _meta are named exactly: JSON names
// are case-sensitive, and a request missing io.modelcontextprotocol/
// protocolVersion or io.modelcontextprotocol/clientCapabilities is malformed
// (MCP base protocol, per-request protocol fields: -32602, on HTTP 400).
// encoding/json matches a struct field under case and Unicode folding, so
// "IO.MODELCONTEXTPROTOCOL/PROTOCOLVERSION" or "…/protocolVerſion" (U+017F)
// must not stand in for the key, nor outvote the key spelled exactly.
func TestModernMetaKeysAreReadByExactName(t *testing.T) {
	const call = `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"echo","arguments":{},` +
		`"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
		`"io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},` +
		`"io.modelcontextprotocol/clientCapabilities":{}}}}`
	const (
		version = `"io.modelcontextprotocol/protocolVersion"`
		caps    = `"io.modelcontextprotocol/clientCapabilities"`
	)
	tests := []struct {
		name, body string
		// wantCode is the error the request gets over Streamable HTTP, with a
		// 2026-07-28 header.
		wantCode int
		// wantVersion is the version the core acts on without a header, as
		// over stdio; wantCoreCode its error, 0 when the request runs.
		wantVersion  string
		wantCoreCode int
	}{
		{"protocolVersion in upper case", strings.Replace(call, version, strings.ToUpper(version), 1), mcp.INVALID_PARAMS, "", 0},
		{"protocolVersion with a long s", strings.Replace(call, version, `"io.modelcontextprotocol/protocolVerſion"`, 1), mcp.INVALID_PARAMS, "", 0},
		{"clientCapabilities in another case", strings.Replace(call, caps, `"IO.modelcontextprotocol/clientCapabilities"`, 1), mcp.INVALID_PARAMS, "", mcp.INVALID_PARAMS},
		{
			"an exact 2025-06-18 and a folded 2026-07-28",
			strings.Replace(call, version+`:"2026-07-28"`, version+`:"2025-06-18","Io.modelcontextprotocol/protocolVersion":"2026-07-28"`, 1),
			mcp.HEADER_MISMATCH, "2025-06-18", 0,
		},
	}

	var calls int
	var seenVersion string
	srv := NewMCPServer("t", "1.0.0", WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("echo"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		calls++
		seenVersion = ""
		if info := RequestProtocolInfoFromContext(ctx); info != nil {
			seenVersion = info.ProtocolVersion
		}
		return mcp.NewToolResultText("ran"), nil
	})
	httpServer := NewStreamableHTTPServer(srv)

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
		req.Header.Set(mcp.HeaderMethod, string(mcp.MethodToolsCall))
		req.Header.Set(mcp.HeaderName, "echo")
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey,
			&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}))
		rec := httptest.NewRecorder()
		httpServer.ServeHTTP(rec, req)
		return rec
	}

	// A params member of the wrong type for the transport's one read, a uri
	// that is no string, makes each check read the body on its own: every
	// row runs both ways.
	for _, tt := range slices.Clip(tests) {
		tt.name += ", read per check"
		tt.body = strings.Replace(tt.body, `"arguments":{}`, `"arguments":{},"uri":5`, 1)
		tests = append(tests, tt)
	}
	for _, body := range []string{call, strings.Replace(call, `"arguments":{}`, `"arguments":{},"uri":5`, 1)} {
		calls = 0
		if rec := post(body); rec.Code != http.StatusOK || calls != 1 {
			t.Fatalf("given the keys spelled exactly, the call runs: status %d, calls %d, %s", rec.Code, calls, rec.Body.String())
		}
	}
	for _, tt := range tests {
		t.Run("Streamable HTTP: "+tt.name, func(t *testing.T) {
			calls = 0
			rec := post(tt.body)
			var resp struct {
				Error *struct {
					Code int `json:"code"`
				} `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
			if calls != 0 || rec.Code != http.StatusBadRequest || resp.Error == nil || resp.Error.Code != tt.wantCode {
				t.Fatalf("given _meta with %s, want 400 with %d and the tool not run; got status %d, tool calls %d, answer %s\nbody %s",
					tt.name, tt.wantCode, rec.Code, calls, bytes.TrimSpace(rec.Body.Bytes()), tt.body)
			}
		})
		// The core's own read, as stdio and in-process sessions reach it: with
		// no header, a key not spelled exactly is no key.
		t.Run("HandleMessage: "+tt.name, func(t *testing.T) {
			calls, seenVersion = 0, "unset"
			resp := srv.HandleMessage(t.Context(), json.RawMessage(tt.body))
			out, _ := json.Marshal(resp)
			if tt.wantCoreCode != 0 {
				errResp, isErr := resp.(mcp.JSONRPCError)
				if calls != 0 || !isErr || errResp.Error.Code != tt.wantCoreCode {
					t.Fatalf("given _meta with %s, want error %d and the tool not run; got tool calls %d, answer %s", tt.name, tt.wantCoreCode, calls, out)
				}
				return
			}
			if calls != 1 || seenVersion != tt.wantVersion {
				t.Fatalf("given _meta with %s, want the tool run under version %q; got tool calls %d, version %q, answer %s",
					tt.name, tt.wantVersion, calls, seenVersion, out)
			}
		})
	}
}
