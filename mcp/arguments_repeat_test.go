package mcp

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/pbednarcik/flexmcp/internal/argsdecode"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// manyNames is an object of n names, the first repeated last when repeat is
// set.
func manyNames(n int, repeat bool) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"n%d":%d`, i, i)
	}
	if repeat {
		b.WriteString(`,"n0":0`)
	}
	b.WriteByte('}')
	return b.String()
}

// nestedObjects is an object depth deep whose innermost object is inner.
func nestedObjects(depth int, inner string) string {
	return strings.Repeat(`{"a":`, depth-1) + inner + strings.Repeat(`}`, depth-1)
}

// namesRepeat answers true for an object that names a member twice, at any
// depth and however the name is written, and false for every other text a
// decode accepts. Mutants it catches: names compared across objects; a name
// of a closed object kept; an escaped name compared by its raw bytes; the
// walk stopped at maxOpenNames or maxOpenObjects without asking jsontext.
func TestNamesRepeat(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		want       bool
	}{
		{"none", `{"a":1,"b":{"c":2}}`, false},
		{"top level", `{"a":1,"a":2}`, true},
		{"object values", `{"meta":{"location":"x"},"meta":{}}`, true},
		{"nested", `{"a":{"b":1,"b":2}}`, true},
		{"in an array", `[{"a":1},{"a":1,"a":2}]`, true},
		{"same name in sibling objects", `{"a":{"x":1},"b":{"x":2}}`, false},
		{"same name nested", `{"x":{"x":{"x":1}}}`, false},
		{"a name of a closed object", `{"a":{"b":1},"b":2}`, false},
		{"escaped", `{"\u0061":1,"a":2}`, true},
		{"escaped, nested", `{"m":{"\u0061":1,"a":2}}`, true},
		{"escaped, apart", `{"\u0061":1,"b":2}`, false},
		{"values are not names", `{"a":"a","b":["a","a"]}`, false},
		{"an escaped quote in a value", `{"a":"x\":y","a":1}`, true},
		{"space before the colon", `{"a" :1, "a"` + "\t\n" + `: 2}`, true},
		{"invalid UTF-8 counts as repeated", "{\"a\xff\":1,\"b\":2}", true},
		{"deep", nestedObjects(maxOpenObjects+2, `{"b":1}`), false},
		{"deep, repeated", nestedObjects(maxOpenObjects+2, `{"b":1,"b":2}`), true},
		{"many names", manyNames(maxOpenNames+1, false), false},
		{"many names, repeated", manyNames(maxOpenNames+1, true), true},
		{"a scalar", `1`, false},
		{"empty", `{}`, false},
		{"not JSON", `"a":1`, false},
		{"not JSON, a close first", `}"a":1`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, namesRepeat([]byte(tc.data)), "%s", tc.data)
		})
	}
}

// namesRepeat allocates nothing on bench/compare's arguments.
func TestNamesRepeatAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	for _, payload := range benchPayloads {
		_, arguments := benchPayloadParams(t, payload)
		require.False(t, namesRepeat(arguments))
		assert.Zero(t, testing.AllocsPerRun(100, func() { namesRepeat(arguments) }), "allocations per namesRepeat of %s", payload)
	}
}

// FuzzNamesRepeatAgreesWithJSONText holds namesRepeat to jsontext's verdict
// on duplicate names, for any text json.Unmarshal accepts: never false where
// a name repeats, and true where none does only for text with invalid UTF-8.
func FuzzNamesRepeatAgreesWithJSONText(f *testing.F) {
	for _, s := range []string{`{"a":1,"a":2}`, `{"a":{"b":1},"c":{"b":2}}`, `{"\u0061":1,"a":2}`,
		`[{"a":1},{"a":1,"a":2}]`, `{"a":"x\":y","a":1}`, manyNames(maxOpenNames+1, true), nestedObjects(maxOpenObjects+2, `{"b":1,"b":2}`)} {
		f.Add([]byte(s))
	}
	for _, s := range argumentsDiffCorpus(f) {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var v any
		if json.Unmarshal(data, &v) != nil {
			return
		}
		want := !jsontext.Value(data).IsValid(repeatOptions)
		got := namesRepeat(data)
		if want || utf8.Valid(data) {
			require.Equal(t, want, got, "%q", data)
		}
	})
}

// repeatArgs has a field of every kind encoding/json merges a member sent
// twice into.
type repeatArgs struct {
	Meta struct {
		Location string `json:"location"`
	} `json:"meta"`
	Tags map[string]string `json:"tags"`
	Ptr  *struct {
		Location string `json:"location"`
	} `json:"ptr"`
	User string `json:"user"`
}

// Arguments that name a member twice bind as their decode reads them, the
// last whole, on each path that binds JSON text: an object value is not
// merged from both. Mutant it catches: bindJSON without namesRepeat.
func TestBindArgumentsRepeatedNameBindsTheDecode(t *testing.T) {
	for _, tc := range []struct{ arguments, last string }{
		{`{"meta":{"location":"toolong"},"meta":{}}`, `{"meta":{}}`},
		{`{"tags":{"a":"toolong"},"tags":{"b":"ok"}}`, `{"tags":{"b":"ok"}}`},
		{`{"ptr":{"location":"toolong"},"ptr":{}}`, `{"ptr":{}}`},
		{`{"meta":{"location":"toolong"},"\u006deta":{}}`, `{"meta":{}}`},
		{`{"user":"a","user":"b"}`, `{"user":"b"}`},
	} {
		var want repeatArgs
		require.NoError(t, json.Unmarshal([]byte(tc.last), &want))
		for _, path := range []string{"raw", "rawmessage", "changed-rawmessage"} {
			var r CallToolRequest
			switch path {
			case "raw":
				r.Params.RawArguments = json.RawMessage(tc.arguments)
			case "rawmessage":
				r.Params.Arguments = json.RawMessage(tc.arguments)
			case "changed-rawmessage":
				r.Params.RawArguments = json.RawMessage(`{"sent":0}`)
				r.Params.sent = r.Params.RawArguments
				argsdecode.MarkExposed(&r.Params)
				r.Params.Arguments = json.RawMessage(tc.arguments)
			}
			var got repeatArgs
			require.NoError(t, r.BindArguments(&got))
			assert.Equal(t, want, got, "%s: %s", path, tc.arguments)
		}
	}
}

// The decode a repeated name is bound from keeps each number as written, so
// one past 2^53 binds exact, and refuses text past its one value, as
// json.Unmarshal does. Mutants it catches: that decode reading numbers as
// float64; text after the value ignored.
func TestBindArgumentsRepeatedNameKeepsNumbersExact(t *testing.T) {
	var got struct {
		ID int64   `json:"id"`
		U  uint64  `json:"u"`
		F  float64 `json:"f"`
		O  struct {
			ID int64 `json:"id"`
		} `json:"o"`
	}
	bind := func(arguments string) error {
		var r CallToolRequest
		r.Params.RawArguments = json.RawMessage(arguments)
		return r.BindArguments(&got)
	}
	require.NoError(t, bind(`{"id":9007199254740993,"u":18446744073709551615,"f":1.5e0,"o":{"id":1,"id":-9007199254740993}}`))
	assert.Equal(t, int64(9007199254740993), got.ID)
	assert.Equal(t, uint64(18446744073709551615), got.U)
	assert.Equal(t, 1.5, got.F) //nolint:testifylint // exact: the literal's own float64
	assert.Equal(t, int64(-9007199254740993), got.O.ID)

	for _, arguments := range []string{`{"id":1,"id":2} {}`, `{"id":1,"id":2}]`, `{"id":1,"id":2}x`} {
		assert.Error(t, bind(arguments), arguments)
	}
}

// A map, as a hook or middleware sets it, that holds JSON text naming a
// member twice binds that member's last value whole, as validation and the
// getters read it, not merged from both. Mutant it catches: bindValue
// without bindJSON's repeat handling.
func TestBindArgumentsMapHoldingRepeatedRawBindsTheLast(t *testing.T) {
	for _, path := range []string{"map", "changed-map"} {
		var r CallToolRequest
		arguments := map[string]any{"o": json.RawMessage(`{"x":{"a":1},"x":{"b":2}}`)}
		switch path {
		case "map":
			r.Params.Arguments = arguments
		case "changed-map":
			r.Params.RawArguments = json.RawMessage(`{"sent":0}`)
			r.Params.sent = r.Params.RawArguments
			argsdecode.MarkExposed(&r.Params)
			r.Params.Arguments = arguments
		}
		var got struct {
			O struct {
				X map[string]any `json:"x"`
			} `json:"o"`
		}
		require.NoError(t, r.BindArguments(&got), path)
		assert.Equal(t, map[string]any{"b": float64(2)}, got.O.X, path)
	}
}
