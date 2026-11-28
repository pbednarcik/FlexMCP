package server

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"reflect"
	"strings"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
)

// FuzzReadEnvelopeMatchesEncodingJSON holds readEnvelope to its contract: a
// message is read by encoding/json's own rules except that a member named
// twice anywhere fails the read. So where it reads, encoding/json reads the
// same envelope; where only encoding/json reads, some object of the message
// names a member twice, as sent or as encoding/json matches names, under
// case and Unicode folding ("name" and "Name"). And where it
// reads, the Mcp-Name check's peek at params names what mcp.ExtractHeaderName
// finds in the params encoding/json reads, the name the request is
// dispatched under.
func FuzzReadEnvelopeMatchesEncodingJSON(f *testing.F) {
	for _, s := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":"x","method":"resources/read","params":{"uri":"file:///a"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tasks/get","params":{"taskId":"abc"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tasks/get","params":{"taskId":5}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"a","Name":"b"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"a","name":"b"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"p","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo"}}`,
		"{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"e\xffcho\"}}",
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":12345678901234567890}}`,
		`{"jsonrpc":"2.0","id":1,"result":{"a":1,"a":2}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":null}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":null,"name":null}}`,
		`[]`, `null`, `{}`, `{"params":[]}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, message []byte) {
		var got, want requestEnvelope
		gotErr := readEnvelope(message, &got)
		wantErr := json.Unmarshal(message, &want)
		if gotErr == nil {
			// Syntax holds, so jsontext refusing it is a name sent twice.
			if !jsontext.Value(message).IsValid(jsontext.AllowInvalidUTF8(true)) {
				t.Fatalf("given %q, which names a member twice, readEnvelope reads it", message)
			}
			if wantErr != nil {
				t.Fatalf("given %q, readEnvelope reads it and encoding/json does not (%v)", message, wantErr)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("given %q, readEnvelope reads\n %#v\nencoding/json\n %#v", message, got, want)
			}
			if name, carries := got.Params.headerName(got.Method); carries {
				var params struct {
					Params json.RawMessage `json:"params"`
				}
				_ = json.Unmarshal(message, &params)
				wantName, wantCarries := mcp.ExtractHeaderName(got.Method, params.Params)
				// With no params at all, the peek reads "" and ExtractHeaderName
				// reads nothing: a non-empty Mcp-Name, which the check requires
				// first, fails against either, as a header mismatch.
				if params.Params == nil {
					return
				}
				if name != wantName || !wantCarries {
					t.Fatalf("given %q, the Mcp-Name check reads %q and mcp.ExtractHeaderName %q (%v)", message, name, wantName, wantCarries)
				}
			}
			return
		}
		if wantErr == nil && !fuzzNamesAMemberTwice(message) {
			t.Fatalf("given %q, which names no member twice, encoding/json reads it and readEnvelope fails: %v", message, gotErr)
		}
	})
}

// fuzzNamesAMemberTwice reports whether some object in message holds two
// names equal under strings.EqualFold.
func fuzzNamesAMemberTwice(message []byte) bool {
	dec := jsontext.NewDecoder(bytes.NewReader(message), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	v, err := dec.ReadValue()
	return err == nil && fuzzValueNamesTwice(v)
}

func fuzzValueNamesTwice(v jsontext.Value) bool {
	kind := v.Kind()
	if kind != '{' && kind != '[' {
		return false
	}
	dec := jsontext.NewDecoder(bytes.NewReader(v), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	if _, err := dec.ReadToken(); err != nil {
		return false
	}
	var names []string
	for dec.PeekKind() != '}' && dec.PeekKind() != ']' {
		if kind == '{' {
			tok, err := dec.ReadToken()
			if err != nil {
				return false
			}
			name := tok.String()
			for _, seen := range names {
				if strings.EqualFold(seen, name) {
					return true
				}
			}
			names = append(names, name)
		}
		member, err := dec.ReadValue()
		if err != nil {
			return false
		}
		if fuzzValueNamesTwice(member) {
			return true
		}
	}
	return false
}
