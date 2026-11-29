package mcp

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// writeAnyValue encodes its value by writeAny, into the encoder json.Marshal
// hands it: one that encodes as json.Marshal does, which writeAny needs.
type writeAnyValue struct{ V any }

func (w writeAnyValue) MarshalJSONTo(enc *jsontext.Encoder) error {
	if !encodesAsMarshal(enc) {
		return errors.New("the encoder does not encode as json.Marshal does")
	}
	return writeAny(enc, w.V)
}

type textKey string

func (k textKey) MarshalText() ([]byte, error) { return []byte("k:" + string(k)), nil }

// writeAnyShapes is every kind of value writeAny writes itself or hands to
// MarshalEncode: escaping, numbers at their format's edges, nil and empty
// containers, values json.Marshal refuses, a cycle and a tree deeper than
// writeAnyDepth.
func writeAnyShapes() []struct {
	name string
	v    any
} {
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	cyclicSlice := []any{nil}
	cyclicSlice[0] = cyclicSlice
	deep := any("leaf")
	for range 200 {
		deep = map[string]any{"d": deep}
	}
	deepArray := any(1.5)
	for range 200 {
		deepArray = []any{deepArray}
	}
	var nilMap map[string]any
	var nilSlice []any
	var nilPtr *Implementation
	return []struct {
		name string
		v    any
	}{
		{"nil", nil},
		{"true", true},
		{"false", false},
		{"string", "plain text"},
		{"html", "<b>a & b</b>"},
		{"quote", `say "hi" \ there`},
		{"control", "tab\tnl\ncr\r\x01\x7f"},
		{"unicode", "héllo wörld ✓"},
		{"u2028", "a b c"},
		{"invalid utf8", "bad\xff\xfeend"},
		{"cesu surrogate", "a\xed\xa0\x80b"},
		{"nul", "a\x00b"},
		{"del", "\x7f"},
		{"slash", "a/b</c>"},
		{"empty", ""},
		{"int", 42},
		{"int neg", -7},
		{"int64 max", int64(math.MaxInt64)},
		{"int64 min", int64(math.MinInt64)},
		{"float", 3.25},
		{"float big", 1e21},
		{"float small", 1e-7},
		{"float edge", 1e20},
		{"float edge small", 1e-6},
		{"float neg0", math.Copysign(0, -1)},
		{"float max", math.MaxFloat64},
		{"float tiny", 5e-324},
		{"float32", float32(1.1)},
		{"uint", uint(3)},
		{"number", json.Number("12.50")},
		{"raw", json.RawMessage(`{ "b" : [1, 2] }`)},
		{"raw bad", json.RawMessage(`{`)},
		{"nan", math.NaN()},
		{"inf", math.Inf(1)},
		{"neg inf", math.Inf(-1)},
		{"nan in map", map[string]any{"a": 1, "n": math.NaN()}},
		{"nil map", nilMap},
		{"nil slice", nilSlice},
		{"nil ptr", nilPtr},
		{"empty map", map[string]any{}},
		{"empty slice", []any{}},
		{"map", map[string]any{"z": 1, "a": "x", "M": true, "ä": 2, "<k>": 3, "a ": 4, "": 5,
			"\U0001F600": 6, "￿": 7, "b\xff": 8, "\"q\"": 9}},
		{"map of nine", map[string]any{"i": 9, "h": 8, "g": 7, "f": 6, "e": 5, "d": 4, "c": 3, "b": 2, "a": 1}},
		{"nested", map[string]any{"type": "object", "properties": map[string]any{
			"a": map[string]any{"type": "string", "enum": []any{"x", "<y>", nil, 1.5}}}}},
		{"slice mixed", []any{1, "two", 3.5, nil, true, []any{}, map[string]any{"k": "v"}}},
		{"typed map", map[string]int{"b": 2, "a": 1}},
		{"typed slice", []string{"<a>", "b"}},
		{"text keys", map[textKey]any{"b": 1, "a": 2}},
		{"struct", Implementation{Name: "n", Version: "1"}},
		{"ptr struct", &Implementation{Name: "<n>", Version: "1"}},
		{"time", time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)},
		{"func", func() {}},
		{"chan", make(chan int)},
		{"in map func", map[string]any{"ok": 1, "bad": func() {}}},
		{"cyclic", cyclic},
		{"cyclic slice", cyclicSlice},
		{"deep", deep},
		{"deep array", deepArray},
		{"long", strings.Repeat("x", 5000)},
	}
}

// writeAny writes what json.Marshal writes for every shape, or fails where
// it fails: alone, and as a member value inside an object. A cycle fails as
// one, as json.Marshal reports it, not as a tree too deep to write.
func TestWriteAnyWritesWhatMarshalWrites(t *testing.T) {
	for _, shape := range writeAnyShapes() {
		t.Run(shape.name, func(t *testing.T) {
			cyclic := strings.HasPrefix(shape.name, "cyclic")
			want, wantErr := json.Marshal(shape.v)
			got, gotErr := json.Marshal(writeAnyValue{shape.v})
			if (wantErr == nil) != (gotErr == nil) {
				t.Fatalf("error %v, json.Marshal's %v", gotErr, wantErr)
			}
			if cyclic && (!isCycleError(wantErr) || !isCycleError(gotErr)) {
				t.Fatalf("error %v, json.Marshal's %v: not a cycle", gotErr, wantErr)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("\n got %s\nwant %s", got, want)
			}
			want, wantErr = json.Marshal(map[string]any{"v": shape.v, "w": 1})
			got, gotErr = json.Marshal(map[string]any{"v": writeAnyValue{shape.v}, "w": 1})
			if (wantErr == nil) != (gotErr == nil) || !bytes.Equal(got, want) {
				t.Fatalf("as a member:\n got %s %v\nwant %s %v", got, gotErr, want, wantErr)
			}
			if cyclic && (!isCycleError(wantErr) || !isCycleError(gotErr)) {
				t.Fatalf("as a member: error %v, json.Marshal's %v: not a cycle", gotErr, wantErr)
			}
		})
	}
}

// isCycleError reports whether err says a cycle was found. The type the text
// names after it is where the encoder was when it found the cycle, which
// writeAny's hand-over at writeAnyDepth can move.
func isCycleError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "encountered a cycle")
}

// A string value is written as a token whatever it holds, so one that needs
// escaping is not copied to the heap to be addressed, as MarshalEncode would
// copy it.
func TestWriteAnyStringAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	v := &writeAnyValue{map[string]any{"html": "<b>a & b</b>", "unicode": "héllo ✓", "u2028": "a\u2028b", "invalid": "bad\xffend"}}
	enc := json.NewEncoder(io.Discard)
	allocs := testing.AllocsPerRun(1000, func() { _ = enc.Encode(v) })
	assert.LessOrEqual(t, allocs, 0.0, "allocations per object of four strings that need escaping written")
}
