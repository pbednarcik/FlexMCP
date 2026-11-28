package server

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
)

// fuzzPostCall is what the echo tool saw on its last call.
type fuzzPostCall struct {
	calls int
	name  string
	args  any
	raw   json.RawMessage
}

// fuzzPostServer is one server for every input of a fuzz worker: the inputs
// of a worker run one at a time, so the record of the last call is the
// input's own.
var fuzzPostServer = sync.OnceValues(func() (*StreamableHTTPServer, *fuzzPostCall) {
	seen := new(fuzzPostCall)
	srv := NewMCPServer("fuzz", "1.0.0", WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("echo"), func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		seen.calls++
		seen.name = request.Params.Name
		seen.args = request.Params.Arguments
		seen.raw = bytes.Clone(request.Params.RawArguments)
		return mcp.NewToolResultText("ok"), nil
	})
	return NewStreamableHTTPServer(srv), seen
})

// FuzzStreamableHTTPPost sends body as a POST to a stateless Streamable HTTP
// server on a loopback address, legacy or modern by mode, with the modern
// Mcp-Method and Mcp-Name headers fuzzed too. What is checked does not come
// from the server's code:
//   - text encoding/json does not take for JSON is a parse error (-32700) with
//     a null id, and JSON it takes is never one (JSON-RPC 2.0 section 5.1);
//   - every answer with a body is one JSON-RPC response whose non-null id is
//     the request's own, a string or an integer, as encoding/json reads it;
//   - the tool runs only for a request read with exact member names, none
//     named twice nor folded onto a JSON-RPC member (the server's #1166 rule),
//     with a valid id, method tools/call and name echo; its arguments are what
//     encoding/json reads from the exact params.arguments; on the modern era
//     the Mcp-Method and Mcp-Name headers name what ran, and _meta carries
//     the header's version and the client's capabilities under their exact
//     names.
//
// A batch (a JSON array) is no message on any era since 2025-06-18, which
// removed batching from the base protocol, so it never runs the tool.
func FuzzStreamableHTTPPost(f *testing.F) {
	legacyCall, modernCall := fuzzLegacyCall, fuzzModernCall
	for _, seed := range []struct {
		body    string
		mode    byte
		hMethod string
		hName   string
	}{
		{legacyCall, 0, "", ""},
		{modernCall, 1, "tools/call", "echo"},
		{strings.Replace(modernCall, `"name":"echo"`, `"name":"echo","Name":"other"`, 1), 1, "tools/call", "echo"},
		{strings.Replace(legacyCall, `"params"`, `"Params"`, 1), 0, "", ""},
		{strings.Replace(legacyCall, `"method"`, `"methoſ"`, 1), 0, "", ""},
		{strings.Replace(legacyCall, `"id":1`, `"id":1,"id":2`, 1), 0, "", ""},
		{strings.Replace(legacyCall, `"id":1`, `"id":9007199254740993`, 1), 0, "", ""},
		{strings.Replace(legacyCall, `"id":1`, `"id":1e2`, 1), 0, "", ""},
		{strings.Replace(legacyCall, `"id":1`, `"id":"\u0000\ud800"`, 1), 0, "", ""},
		{strings.Replace(legacyCall, `{"a":1,"b":"x"}`, `{"a":1,"a":2,"a":3}`, 1), 0, "", ""},
		{legacyCall + " \n", 2, "", ""},
		{strings.Replace(legacyCall, `"echo"`, `"echo","name":"echo"`, 1), 0, "", ""},
		{`[` + legacyCall + `]`, 0, "", ""},
		{`[` + modernCall + `,` + modernCall + `]`, 1, "tools/call", "echo"},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","_meta":[]}}`, 0, "", ""},
		{`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"echo"}}`, 0, "", ""},
		{`{"jsonrpc":"2.0","id":1,"result":{}}`, 0, "", ""},
		{`{"jsonrpc":"2.0","id":1`, 0, "", ""},
		{"{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"ec\xffho\"}}", 0, "", ""},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"n":1e400}}}`, 0, "", ""},
	} {
		f.Add([]byte(seed.body), seed.mode, seed.hMethod, seed.hName)
	}
	f.Fuzz(func(t *testing.T, body []byte, mode byte, hMethod, hName string) {
		rec, seen := fuzzPost(body, mode, hMethod, hName)
		modern := mode&1 != 0

		ctx := func() string {
			return "mode=" + strconv.Itoa(int(mode&3)) + " Mcp-Method=" + strconvQuote(hMethod) + " Mcp-Name=" + strconvQuote(hName) +
				"\nbody=" + strconvQuote(string(body)) + "\nstatus=" + http.StatusText(rec.Code) +
				" answer=" + strconvQuote(rec.Body.String())
		}

		valid := json.Valid(body)
		resp, hasResp := fuzzResponseOf(t, rec, ctx)
		if hasResp {
			code := fuzzErrorCode(resp)
			if !valid && code != mcp.PARSE_ERROR {
				t.Fatalf("encoding/json refuses the body, so the answer is a parse error (-32700), got code %d\n%s", code, ctx())
			}
			if valid && code == mcp.PARSE_ERROR {
				t.Fatalf("encoding/json takes the body for JSON, so the answer is no parse error\n%s", ctx())
			}
			fuzzCheckEchoedID(t, body, resp, ctx)
		} else if !valid {
			t.Fatalf("encoding/json refuses the body, so a parse error is answered, got no JSON-RPC answer\n%s", ctx())
		}

		if seen.calls == 0 {
			return
		}
		if seen.calls != 1 {
			t.Fatalf("one request ran the tool %d times\n%s", seen.calls, ctx())
		}
		exact, ok := fuzzExactMembers(body)
		if !ok {
			t.Fatalf("the tool ran for a body that is no object with exact, distinct, unfolded JSON-RPC member names\n%s", ctx())
		}
		var version, method string
		if json.Unmarshal(exact["jsonrpc"], &version) != nil || version != "2.0" {
			t.Fatalf("the tool ran with jsonrpc %s, not \"2.0\"\n%s", exact["jsonrpc"], ctx())
		}
		if json.Unmarshal(exact["method"], &method) != nil || method != "tools/call" {
			t.Fatalf("the tool ran for method %s, not tools/call\n%s", exact["method"], ctx())
		}
		if !fuzzValidRequestID(exact["id"]) {
			t.Fatalf("the tool ran for id %q, which is no string or integer\n%s", exact["id"], ctx())
		}
		params, ok := fuzzExactParams(exact["params"])
		if !ok {
			t.Fatalf("the tool ran for params %s, no object with exact, distinct params member names\n%s", exact["params"], ctx())
		}
		var name string
		if json.Unmarshal(params["name"], &name) != nil || name != "echo" || seen.name != "echo" {
			t.Fatalf("the tool echo ran for params.name %s, handler saw %q\n%s", params["name"], seen.name, ctx())
		}
		var wantArgs any
		if rawArgs, sent := params["arguments"]; sent {
			if err := json.Unmarshal(rawArgs, &wantArgs); err != nil {
				t.Fatalf("the tool ran with arguments encoding/json refuses (%v)\n%s", err, ctx())
			}
			if len(seen.raw) > 0 && !bytes.Equal(bytes.TrimSpace(seen.raw), bytes.TrimSpace(rawArgs)) {
				t.Fatalf("RawArguments %q are not the arguments sent %q\n%s", seen.raw, rawArgs, ctx())
			}
		}
		if seen.args != nil && !reflect.DeepEqual(seen.args, wantArgs) {
			t.Fatalf("the tool's arguments differ from encoding/json's read:\n got  %#v\n want %#v\n%s", seen.args, wantArgs, ctx())
		}
		if modern {
			if hMethod != "tools/call" {
				t.Fatalf("a modern tools/call ran with Mcp-Method %q\n%s", hMethod, ctx())
			}
			decoded, ok := mcp.DecodeHeaderValue(hName)
			if !ok || decoded != "echo" {
				t.Fatalf("a modern call of echo ran with Mcp-Name %q (decoded %q, ok %v)\n%s", hName, decoded, ok, ctx())
			}
			// Every modern request carries its version and capabilities in
			// _meta, under their exact names, the version the header's.
			meta, ok := fuzzMembers(params["_meta"], fuzzMetaNames)
			var version string
			if !ok || json.Unmarshal(meta[mcp.MetaKeyProtocolVersion], &version) != nil || version != mcp.ProtocolVersion20260728 ||
				jsontext.Value(meta[mcp.MetaKeyClientCapabilities]).Kind() != '{' {
				t.Fatalf("a modern call ran with a _meta whose protocolVersion is not the header's 2026-07-28 or whose "+
					"clientCapabilities is no object, under their exact names: %s\n%s", params["_meta"], ctx())
			}
		}
	})
}

const (
	fuzzLegacyCall = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"a":1,"b":"x"}}}`
	fuzzModernCall = `{"jsonrpc":"2.0","id":"r1","method":"tools/call","params":{"name":"echo","arguments":{"k":[1,2,{"z":null}]},` +
		`"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},` +
		`"io.modelcontextprotocol/clientCapabilities":{}}}}`
)

// The fuzzer's two well-formed seeds run the tool, so its checks of what
// ran are reached at all: a fuzzer whose server refused every request would
// pass them vacuously.
func TestFuzzStreamableHTTPPostSeedsRunTheTool(t *testing.T) {
	for _, tt := range []struct {
		name, body     string
		mode           byte
		hMethod, hName string
	}{
		{"legacy, no version header", fuzzLegacyCall, 0, "", ""},
		{"legacy, 2025-06-18 header", fuzzLegacyCall, 2, "", ""},
		{"modern", fuzzModernCall, 1, "tools/call", "echo"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec, seen := fuzzPost([]byte(tt.body), tt.mode, tt.hMethod, tt.hName)
			if seen.calls != 1 || seen.name != "echo" {
				t.Fatalf("given the %s seed, the echo tool runs once; got %d calls, name %q, answer %d %s",
					tt.name, seen.calls, seen.name, rec.Code, rec.Body.String())
			}
		})
	}
}

// fuzzPost posts body as FuzzStreamableHTTPPost does and returns the answer
// and what the echo tool saw.
func fuzzPost(body []byte, mode byte, hMethod, hName string) (*httptest.ResponseRecorder, *fuzzPostCall) {
	h, seen := fuzzPostServer()
	*seen = fuzzPostCall{}
	req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if mode&1 != 0 {
		req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20260728)
		req.Header.Set(mcp.HeaderMethod, hMethod)
		req.Header.Set(mcp.HeaderName, hName)
	} else if mode&2 != 0 {
		req.Header.Set(mcp.HeaderProtocolVersion, mcp.ProtocolVersion20250618)
	}
	req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey,
		&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, seen
}

func strconvQuote(s string) string {
	if len(s) > 600 {
		s = s[:600] + "..."
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// fuzzResponseOf reads the recorded answer: false for one with no body (202
// or an HTTP refusal in text), else the one JSON-RPC response it holds, as
// JSON or as the one SSE event of a JSON-RPC answer.
func fuzzResponseOf(t *testing.T, rec *httptest.ResponseRecorder, ctx func() string) (map[string]jsontext.Value, bool) {
	t.Helper()
	ct := rec.Header().Get("Content-Type")
	data := rec.Body.Bytes()
	switch {
	case strings.HasPrefix(ct, "application/json"):
	case strings.HasPrefix(ct, "text/event-stream"):
		var last []byte
		for line := range bytes.SplitSeq(data, []byte("\n")) {
			if rest, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				last = bytes.TrimSpace(rest)
			}
		}
		data = last
	default:
		if rec.Code == http.StatusOK {
			t.Fatalf("a 200 answer is JSON or SSE, got Content-Type %q\n%s", ct, ctx())
		}
		return nil, false
	}
	var resp map[string]jsontext.Value
	if err := json.Unmarshal(data, &resp); err != nil {
		t.Fatalf("the answer is no JSON object (%v)\n%s", err, ctx())
	}
	if string(resp["jsonrpc"]) != `"2.0"` {
		t.Fatalf("the answer's jsonrpc is %s\n%s", resp["jsonrpc"], ctx())
	}
	_, hasResult := resp["result"]
	_, hasError := resp["error"]
	if hasResult == hasError {
		t.Fatalf("an answer holds exactly one of result and error\n%s", ctx())
	}
	if _, ok := resp["id"]; !ok {
		t.Fatalf("an answer always has an id member, null when none could be read\n%s", ctx())
	}
	return resp, true
}

func fuzzErrorCode(resp map[string]jsontext.Value) int {
	var e struct {
		Code int `json:"code"`
	}
	if raw, ok := resp["error"]; ok && json.Unmarshal(raw, &e) == nil {
		return e.Code
	}
	return 0
}

// fuzzCheckEchoedID checks a non-null answered id is the request's: the
// same string, or the same integer, as encoding/json reads the body's
// exactly named id.
func fuzzCheckEchoedID(t *testing.T, body []byte, resp map[string]jsontext.Value, ctx func() string) {
	t.Helper()
	got := resp["id"]
	if string(got) == "null" {
		return
	}
	var top map[string]jsontext.Value
	if !fuzzIsObject(body) || json.Unmarshal(body, &top) != nil {
		t.Fatalf("an id %s is answered for a body with no object to take it from\n%s", got, ctx())
	}
	// Of an id sent twice, json.Unmarshal keeps the last; the server answers
	// the id spelled as defined, when there is one and only one, and refuses
	// the rest. Either way an answered id is one the client sent.
	sent := fuzzAllExact(body, "id")
	for _, want := range sent {
		if fuzzSameID(want, got) {
			return
		}
	}
	t.Fatalf("answered id %s is none of the ids sent %q\n%s", got, sent, ctx())
}

func fuzzSameID(want, got jsontext.Value) bool {
	switch want.Kind() {
	case '"':
		var a, b string
		return got.Kind() == '"' && json.Unmarshal(want, &a) == nil && json.Unmarshal(got, &b) == nil && a == b
	case '0':
		a, okA := fuzzRat(want)
		b, okB := fuzzRat(got)
		if !okA || !okB {
			// A literal too large to compare by value is compared by text.
			return bytes.Equal(want, got)
		}
		return got.Kind() == '0' && a.Cmp(b) == 0
	}
	return false
}

// fuzzRat is the exact value of a JSON number literal; false for one whose
// exponent is past 1000, which is not judged by value.
func fuzzRat(lit jsontext.Value) (*big.Rat, bool) {
	s := string(lit)
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exp, err := strconv.Atoi(strings.TrimPrefix(s[i+1:], "+"))
		if err != nil || exp > 1000 || exp < -1000 {
			return nil, false
		}
	}
	if len(s) > 2000 {
		return nil, false
	}
	return new(big.Rat).SetString(s)
}

func fuzzIsObject(body []byte) bool {
	return jsontext.Value(bytes.TrimSpace(body)).Kind() == '{'
}

// fuzzAllExact is every value of the top-level member named exactly name.
func fuzzAllExact(body []byte, name string) []jsontext.Value {
	dec := jsontext.NewDecoder(bytes.NewReader(body), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return nil
	}
	var out []jsontext.Value
	for dec.PeekKind() != '}' {
		tok, err := dec.ReadToken()
		if err != nil {
			return out
		}
		key := tok.String()
		v, err := dec.ReadValue()
		if err != nil {
			return out
		}
		if key == name {
			out = append(out, bytes.Clone(v))
		}
	}
	return out
}

var (
	fuzzMetaNames = []string{
		mcp.MetaKeyProtocolVersion, mcp.MetaKeyClientInfo, mcp.MetaKeyClientCapabilities, mcp.MetaKeyLogLevel,
	}
	fuzzEnvelopeNames = []string{"jsonrpc", "method", "id", "params", "result", "error"}
	fuzzParamsNames   = []string{
		"_meta", "name", "arguments", "uri", "cursor", "taskId", "requestId",
		"inputResponses", "requestState", "task", "level", "ref", "argument",
		"context", "notifications", "protocolVersion", "capabilities", "clientInfo",
	}
)

// fuzzExactMembers reads body's top-level object by exact names: false when
// it is no object, or a JSON-RPC member is named twice, or a name differs
// from one only by case or Unicode folding.
func fuzzExactMembers(body []byte) (map[string]jsontext.Value, bool) {
	return fuzzMembers(body, fuzzEnvelopeNames)
}

func fuzzExactParams(raw jsontext.Value) (map[string]jsontext.Value, bool) {
	return fuzzMembers(raw, fuzzParamsNames)
}

func fuzzMembers(raw []byte, defined []string) (map[string]jsontext.Value, bool) {
	dec := jsontext.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return nil, false
	}
	out := make(map[string]jsontext.Value)
	for dec.PeekKind() != '}' {
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, false
		}
		name := tok.String()
		v, err := dec.ReadValue()
		if err != nil {
			return nil, false
		}
		for _, d := range defined {
			if name == d {
				if _, twice := out[name]; twice {
					return nil, false
				}
			} else if strings.EqualFold(name, d) {
				return nil, false
			}
		}
		out[name] = bytes.Clone(v)
	}
	return out, true
}

// fuzzValidRequestID reports whether raw may be a request id: a string, or a
// number with an integer value (MCP base protocol: string or integer); a
// number too large to judge by value is let through.
func fuzzValidRequestID(raw jsontext.Value) bool {
	switch raw.Kind() {
	case '"':
		return true
	case '0':
		r, ok := fuzzRat(raw)
		return !ok || r.IsInt()
	}
	return false
}
