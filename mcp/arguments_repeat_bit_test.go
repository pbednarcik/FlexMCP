package mcp

import (
	"encoding/json"
	"encoding/json/jsontext"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/internal/argsdecode"
)

// escapedNames is an object of n names, each written with an escape, the
// first repeated last, unescaped, when repeat is set.
func escapedNames(n int, repeat bool) string {
	s := strings.Replace(manyNames(n, repeat), `"n`, `"\u006e`, n)
	return s
}

// namesRepeat allocates nothing where the walk outgrows its own arrays: past
// maxOpenNames names, past maxOpenObjects objects nested, or on a name
// written with an escape, with or without a repeated name. Mutant it
// catches: the question left to jsontext's duplicate check, which allocates
// for each name past its own small set.
func TestNamesRepeatPastTheWalkAllocatesNothing(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	for _, tc := range []struct {
		data string
		want bool
	}{
		{manyNames(maxOpenNames+1, false), false},
		{manyNames(maxOpenNames+1, true), true},
		{manyNames(200, false), false},
		{manyNames(200, true), true},
		{escapedNames(200, false), false},
		{escapedNames(200, true), true},
		{nestedObjects(maxOpenObjects+2, `{"b":1}`), false},
		{nestedObjects(maxOpenObjects+2, `{"b":1,"b":2}`), true},
		{`{"\u0061":1,"b":2}`, false},
	} {
		data := []byte(tc.data)
		require.Equal(t, tc.want, namesRepeat(data), "%.80s", tc.data)
		assert.Zero(t, testing.AllocsPerRun(100, func() { namesRepeat(data) }), "allocations per namesRepeat of %.80s", tc.data)
	}
}

// namesRepeatLarge, the walk past the fast one's arrays, answers what
// jsontext answers when it refuses a name an object holds twice: true for
// such a name, compared as decoded, its invalid UTF-8 and lone surrogates as
// U+FFFD, and true for text that is not JSON. Mutants it catches: names
// compared by their raw bytes; names of a closed object kept; validity not
// checked.
func TestNamesRepeatLargeAgreesWithJSONText(t *testing.T) {
	for _, data := range []string{
		`{"a":1,"a":2}`, `{"\u0061":1,"a":2}`, `{"a":{"b":1},"b":2}`, `{"a":{"x":1},"b":{"x":2}}`,
		"{\"\xff\":1,\"\xfe\":2}", "{\"\xff\":1,\"\\ufffd\":2}", `{"\ud800":1,"\udbff":2}`, `{"\ud800":1,"a":2}`,
		`{"a":1,"a":2`, `{"a":1}x`, `[{"a":1},{"a":1,"a":2}]`, `{"a":"{\"a\":1,\"a\":2}"}`,
		manyNames(300, true), escapedNames(300, true), nestedObjects(100, `{"b":1,"b":2}`), nestedObjects(100, `{"b":1}`),
	} {
		want := !jsontext.Value(data).IsValid(repeatOptions)
		assert.Equal(t, want, namesRepeatLarge([]byte(data)), "%.80q", data)
	}
}

// Names of one sum are compared by their text: two names whose sums agree
// repeat only when their text does, wherever they lie among the names of
// that sum. Mutants it catches: an equal sum taken for a repeat; only
// neighbours of one sum compared.
func TestSortedNamesRepeatComparesNamesOfOneSum(t *testing.T) {
	data := []byte(`abcdab`)
	unq := []byte(`cd`)
	ab, cd, ab2 := nameSpan{sum: 7, start: 0, end: 2}, nameSpan{sum: 7, start: 2, end: 4}, nameSpan{sum: 7, start: 4, end: 6}
	cdUnq := nameSpan{sum: 7, start: 0, end: 2, unquoted: true}
	for _, tc := range []struct {
		name  string
		names []nameSpan
		want  bool
	}{
		{"one sum, two texts", []nameSpan{ab, cd}, false},
		{"one sum, a text twice apart", []nameSpan{ab, cd, ab2}, true},
		{"one sum, a text twice, one decoded", []nameSpan{ab, cd, cdUnq}, true},
		{"two sums, one text", []nameSpan{ab, {sum: 8, start: 4, end: 6}}, false},
	} {
		assert.Equal(t, tc.want, sortedNamesRepeat(slices.Clone(tc.names), data, unq), tc.name)
	}
}

// FuzzNamesRepeatLargeAgreesWithJSONText holds namesRepeatLarge to
// jsontext's duplicate check on any text, JSON or not.
func FuzzNamesRepeatLargeAgreesWithJSONText(f *testing.F) {
	for _, s := range []string{`{"a":1,"a":2}`, `{"\u0061":1,"a":2}`, "{\"\xff\":1,\"\xfe\":2}", `{"\ud800":1,"\udbff":2}`,
		`[{"a":1},{"b":{"a":1,"\u0061":2}}]`, `{"a":1,"a":2`, manyNames(maxOpenNames+1, true)} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		require.Equal(t, !jsontext.Value(data).IsValid(repeatOptions), namesRepeatLarge(data), "%q", data)
	})
}

// A call decoded at once notes whether its arguments name a member twice, at
// any depth, as namesRepeat would answer for them; one whose arguments are
// left to the getters, or decoded by json.Unmarshal itself, notes nothing.
// Mutants it catches: the note taken at the top level only; set by a map's
// growth rather than its lack; kept from a previous decode.
func TestDecodeNotesRepeatedNames(t *testing.T) {
	for _, tc := range []struct {
		arguments string
		onDemand  bool
		want      repeatState
	}{
		{`{"a":1,"b":{"a":2}}`, false, repeatNone},
		{`{"a":1,"a":2}`, false, repeatFound},
		{`{"m":{"a":1,"\u0061":2}}`, false, repeatFound},
		{`{"l":[{"a":1},{"a":1,"a":2}]}`, false, repeatFound},
		{manyNames(200, true), false, repeatFound},
		{manyNames(200, false), false, repeatNone},
		{`{"a":1,"a":2}`, true, repeatUnknown},
		{`{"a":1e400}`, false, repeatUnknown},
	} {
		p := CallToolParams{sentRepeat: repeatFound}
		if tc.onDemand {
			p.onDemand = func(string) bool { return true }
		}
		err := json.Unmarshal([]byte(`{"name":"t","arguments":`+tc.arguments+`}`), &p)
		if tc.arguments == `{"a":1e400}` {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		assert.Equal(t, tc.want, p.sentRepeat, "%.80s onDemand=%v", tc.arguments, tc.onDemand)
	}
}

// FuzzDecodeNoteAgreesWithNamesRepeat holds the note a decode at once takes
// to namesRepeat's answer for the same bytes.
func FuzzDecodeNoteAgreesWithNamesRepeat(f *testing.F) {
	for _, s := range []string{`{"a":1,"a":2}`, `{"m":{"a":1,"\u0061":2}}`, `{"a":{"b":1},"b":2}`, manyNames(maxOpenNames+1, true)} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, arguments []byte) {
		var p CallToolParams
		if json.Unmarshal([]byte(`{"name":"t","arguments":`+string(arguments)+`}`), &p) != nil || p.sentRepeat == repeatUnknown {
			return
		}
		require.Equal(t, namesRepeat(p.RawArguments), p.sentRepeat == repeatFound, "%q", arguments)
	})
}

// countRepeatScans counts the scans for repeated names while it runs f.
func countRepeatScans(t *testing.T, f func()) int {
	t.Helper()
	scans := 0
	scan := repeatScan
	repeatScan = func(data []byte) bool {
		scans++
		return scan(data)
	}
	defer func() { repeatScan = scan }()
	f()
	return scans
}

// The bind of a call decoded at once reads the note rather than scan its
// bytes again; bytes no decode read are scanned: arguments left to the
// getters, bytes set in process, and bytes the handler put in RawArguments
// in place of those decoded. Both bind the last of a repeated member whole.
// Mutants it catches: the note ignored; the note trusted for bytes other
// than those decoded.
func TestBindArgumentsReadsTheDecodeNote(t *testing.T) {
	type args struct {
		Meta struct {
			Location string `json:"location"`
			Other    string `json:"other"`
		} `json:"meta"`
	}
	const repeated = `{"meta":{"location":"a"},"meta":{"other":"b"}}`
	const unique = `{"meta":{"location":"a"},"mexa":{"other":"b"}}`
	for _, tc := range []struct {
		name, sent, bound string
		onDemand          bool
		scans             int
		location, other   string
	}{
		{"repeated, at once", repeated, "", false, 0, "", "b"},
		{"unique, at once", unique, "", false, 0, "a", ""},
		{"repeated, on demand", repeated, "", true, 1, "", "b"},
		{"unique sent, repeated bytes set since", unique, repeated, false, 1, "", "b"},
		{"in process", "", repeated, false, 1, "", "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r CallToolRequest
			if tc.sent != "" {
				if tc.onDemand {
					r.Params.onDemand = func(string) bool { return true }
				}
				require.NoError(t, json.Unmarshal([]byte(`{"name":"t","arguments":`+tc.sent+`}`), &r.Params))
				r.Params.onDemand = nil
			}
			if tc.bound != "" {
				r.Params.RawArguments = json.RawMessage(tc.bound)
			}
			var got args
			scans := countRepeatScans(t, func() { require.NoError(t, r.BindArguments(&got)) })
			assert.Equal(t, tc.scans, scans, "scans")
			assert.Equal(t, tc.location, got.Meta.Location)
			assert.Equal(t, tc.other, got.Meta.Other)
		})
	}
}

// Params a middleware built field by field around the call's bytes are given
// the call's note with those bytes, and their bind reads it. Mutant it
// catches: the note not carried through CallOf and rejoined (one scan).
func TestRejoinedKeepsTheDecodeNote(t *testing.T) {
	var sent CallToolParams
	require.NoError(t, json.Unmarshal([]byte(`{"name":"t","arguments":{"a":{"b":1},"a":{"c":2}}}`), &sent))
	argsdecode.MarkExposed(&sent)
	call := argsdecode.CallOf.(func(CallToolParams) argsdecode.Call)(sent)
	r := CallToolRequest{Params: CallToolParams{Name: "t", RawArguments: sent.RawArguments}.rejoined(call)}
	require.Equal(t, repeatFound, r.Params.sentRepeat)
	var got map[string]map[string]int
	assert.Zero(t, countRepeatScans(t, func() { require.NoError(t, r.BindArguments(&got)) }), "scans")
	assert.Equal(t, map[string]map[string]int{"a": {"c": 2}}, got)
}

// A typed bind of a call decoded at once whose arguments hold 200 members
// costs what the bind of the same bytes into the same target costs,
// with no scan for repeated names, and the bind of the same bytes no decode
// read costs at most one allocation more: the scan allocates nothing.
// Ceilings measured with testing.AllocsPerRun. Mutant it catches: the scan
// past maxOpenNames left to jsontext (222 allocations).
func TestBindArgumentsManyNamesAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	var target struct {
		N0   int `json:"n0"`
		N199 int `json:"n199"`
	}
	data := []byte(manyNames(200, false))
	direct := testing.AllocsPerRun(100, func() { _ = unmarshalArguments(data, &target) })
	var decoded CallToolRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"t","arguments":`+string(data)+`}`), &decoded.Params))
	inProcess := CallToolRequest{Params: CallToolParams{RawArguments: data}}
	atOnce := testing.AllocsPerRun(100, func() { _ = decoded.BindArguments(&target) })
	unknown := testing.AllocsPerRun(100, func() { _ = inProcess.BindArguments(&target) })
	t.Logf("allocations per bind of 200 members: unmarshal %v, decoded at once %v, in process %v", direct, atOnce, unknown)
	assert.LessOrEqual(t, atOnce, direct+1, "decoded at once")
	assert.LessOrEqual(t, unknown, direct+1, "in process")
	assert.Equal(t, 199, target.N199)
}

// rawText is a value whose own encoding is the JSON text it holds, as a
// json.RawMessage's is.
type rawText string

func (r rawText) MarshalJSON() ([]byte, error) { return []byte(r), nil }

// A map whose values the getters' decode could hold, and nothing else, cannot
// encode a member twice, and its bind scans nothing; a map holding JSON text,
// a json.RawMessage or another value that encodes itself, is scanned, and a
// repeat in it binds the last whole. Mutants it catches: every map scanned;
// a map holding text bound without the scan.
func TestBindArgumentsScansOnlyAMapThatHoldsText(t *testing.T) {
	type args struct {
		O struct {
			X map[string]any `json:"x"`
		} `json:"o"`
		N json.Number `json:"n"`
	}
	plain := func() map[string]any {
		return map[string]any{
			"o": map[string]any{"x": map[string]any{"b": float64(2)}, "s": "t", "l": []any{true, nil, float64(1), json.Number("9007199254740993")}},
			"n": json.Number("9007199254740993"),
		}
	}
	for _, tc := range []struct {
		name  string
		o     any
		scans int
	}{
		{"plain values", nil, 0},
		{"a json.RawMessage", json.RawMessage(`{"x":{"a":1},"x":{"b":2}}`), 1},
		{"a json.RawMessage in a list", []any{json.RawMessage(`{"a":1}`)}, 1},
		{"a value that encodes itself", rawText(`{"x":{"a":1},"x":{"b":2}}`), 1},
		{"a typed map", map[string]map[string]int{"x": {"b": 2}}, 1},
		{"a name that is not UTF-8", map[string]any{"x": map[string]any{"b": float64(2)}, "k\xff": float64(1)}, 1},
	} {
		for _, path := range []string{"map", "changed-map"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				arguments := plain()
				if tc.o != nil {
					arguments["o"] = tc.o
				}
				var r CallToolRequest
				if path == "changed-map" {
					r.Params.RawArguments = json.RawMessage(`{"sent":0}`)
					r.Params.sent = r.Params.RawArguments
					argsdecode.MarkExposed(&r.Params)
				}
				r.Params.Arguments = arguments
				want := tc.scans
				if path == "changed-map" {
					want++ // the bytes sent, told against the map
				}
				var got args
				var err error
				scans := countRepeatScans(t, func() { err = r.BindArguments(&got) })
				if _, isList := tc.o.([]any); isList {
					// The list does not bind the struct; only the scan counts.
					assert.Equal(t, want, scans, "scans")
					return
				}
				require.NoError(t, err)
				assert.Equal(t, want, scans, "scans")
				assert.Equal(t, map[string]any{"b": float64(2)}, got.O.X)
				assert.Equal(t, json.Number("9007199254740993"), got.N)
			})
		}
	}
}
