package mcp

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// argumentsHold answers true only for a value equal to the decode of what
// was sent, and false at any doubt. Mutants it catches: the names' count and
// sum removed (a name added); the sum removed (a duplicated name beside one
// added), or left out for a name with an escape; escapes compared by their
// raw bytes; a surrogate pair not joined; invalid UTF-8 taken as the text it
// stands for.
func TestArgumentsHold(t *testing.T) {
	for _, tc := range []struct {
		name, sent string
		v          any
		want       bool
	}{
		{"object", `{"a":1,"b":"x"}`, map[string]any{"a": 1.0, "b": "x"}, true},
		{"object, space", " { \"a\" :\t1 ,\n\"b\" : [ ] } ", map[string]any{"a": 1.0, "b": []any{}}, true},
		{"value changed", `{"a":1}`, map[string]any{"a": 2.0}, false},
		{"name added", `{"a":1}`, map[string]any{"a": 1.0, "b": 2.0}, false},
		{"name removed", `{"a":1,"b":2}`, map[string]any{"a": 1.0}, false},
		{"duplicate beside a name added", `{"a":1,"a":1}`, map[string]any{"a": 1.0, "b": 2.0}, false},
		{"duplicate, a doubt", `{"a":1,"a":1}`, map[string]any{"a": 1.0}, false},
		{"escaped name", `{"\u0061":1}`, map[string]any{"a": 1.0}, true},
		{"escaped name changed", `{"\u0061":1}`, map[string]any{"a": 2.0}, false},
		{"escaped duplicate beside a name added", `{"\u0061":1,"a":1}`, map[string]any{"a": 1.0, "b": 2.0}, false},
		{"escaped name not found", `{"\u0062":1}`, map[string]any{"a": 1.0}, false},
		{"escaped name past the buffer, a doubt", `{"\u0061` + strings.Repeat("a", maxEscapedName) + `":1}`,
			map[string]any{strings.Repeat("a", maxEscapedName+1): 1.0}, false},
		{"escapes", `"\"\\\/\b\f\n\r\t\u00e9"`, "\"\\/\b\f\n\r\t\u00e9", true},
		{"an escape is not its text", `"\n"`, `\n`, false},
		{"surrogate pair", `"\ud83d\ude00"`, "\U0001F600", true},
		{"surrogate pair, a name", `{"\ud83d\ude00":1}`, map[string]any{"\U0001F600": 1.0}, true},
		{"lone surrogate", `"\ud83dx"`, "�x", true},
		{"invalid UTF-8, a doubt", "\"\xff\"", "�", false},
		{"invalid UTF-8 name, a doubt", "{\"\xff\":1}", map[string]any{"\xff": 1.0}, false},
		{"invalid UTF-8 held as sent, a doubt", "{\"a\":\"\xff\"}", map[string]any{"a": "\xff"}, false},
		{"array", `[1,"a",null,true,false]`, []any{1.0, "a", nil, true, false}, true},
		{"array shorter", `[1,2]`, []any{1.0}, false},
		{"array longer", `[1]`, []any{1.0, 2.0}, false},
		{"empty object", `{}`, map[string]any{}, true},
		{"nil map", `{}`, map[string]any(nil), false},
		{"empty array", `[]`, []any{}, true},
		{"nil slice", `[]`, []any(nil), false},
		{"null", `null`, nil, true},
		{"null is not an object", `null`, map[string]any{}, false},
		{"number past 2^53 reads rounded", `9007199254740993`, 9007199254740992.0, true},
		{"exponent", `1e0`, 1.0, true},
		{"minus zero", `-0`, 0.0, true},
		{"long literal", `123456789012345678901234567890`, 1.2345678901234568e29, true},
		{"an int is not a float64", `{"a":1}`, map[string]any{"a": 1}, false},
		{"a map of another type", `{"a":1}`, map[string]float64{"a": 1}, false},
		{"bool", `true`, false, false},
		{"trailing data", `1 2`, 1.0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, argumentsHold([]byte(tc.sent), tc.v))
		})
	}
}

// A cyclic value cannot make argumentsHold loop: the walk follows what was
// sent. Mutant it catches: a walk driven by the value.
func TestArgumentsHoldCycle(t *testing.T) {
	m := map[string]any{}
	m["a"] = m
	assert.False(t, argumentsHold([]byte(`{"a":{"a":{"a":1}}}`), m))
	l := []any{nil}
	l[0] = l
	assert.False(t, argumentsHold([]byte(`[[[1]]]`), l))
}

// argumentsHold allocates nothing, on bench/compare's arguments and on a call
// with escapes, a long name, an exponent and an 18-digit literal. Mutant it
// catches: a decode in the comparator.
func TestArgumentsHoldAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	sent := [][]byte{[]byte(`{"k\u00e9y":"caf\u00e9 \ud83d\ude00","n":[1.5e3,-0,123456789012345678],"` +
		"a-long-name-past-thirty-two-bytes-of-it" + `":{"b":true}}`)}
	for _, payload := range benchPayloads {
		_, arguments := benchPayloadParams(t, payload)
		sent = append(sent, arguments)
	}
	for _, data := range sent {
		var v any
		require.NoError(t, json.Unmarshal(data, &v))
		require.True(t, argumentsHold(data, v), "%s", data)
		allocs := testing.AllocsPerRun(100, func() { argumentsHold(data, v) })
		assert.Zero(t, allocs, "allocations per argumentsHold of %.60s", data)
	}
}

// argumentsHold's work grows with the bytes sent, not with the square of the
// names, when every name holds an escape: it reads each character of an
// escaped string once. Counted, not timed, so that a busy machine cannot fail
// it. Mutant it catches: an escaped name looked up by ranging over the map.
func TestArgumentsHoldEscapedNamesLinear(t *testing.T) {
	const names = 2000
	var b strings.Builder
	m := make(map[string]any, names)
	b.WriteByte('{')
	for i := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"\u006b%06d":"\u0076"`, i)
		m[fmt.Sprintf("k%06d", i)] = "v"
	}
	b.WriteByte('}')
	h := holdWalk{data: []byte(b.String())}
	require.True(t, h.value(m))
	assert.Equal(t, 8*names, h.unescaped, "characters read out of escaped strings: 7 a name, 1 a value")
}

// The walk notes a false it answered for a string it could not read, so that
// the bind settles it by decoding, and notes none for a difference it found.
// Mutants it catches: a doubt not noted, at each place one arises.
func TestArgumentsHoldNotesItsDoubts(t *testing.T) {
	deep := strings.Repeat(`{"a":`, 40)
	for _, tc := range []struct {
		name, sent string
		doubt      bool
	}{
		{"an escaped name past the buffer", `{"\u0061` + strings.Repeat("a", maxEscapedName) + `":1}`, true},
		{"invalid UTF-8 in an escaped name", `{"\u0061` + "\xff" + `":1}`, true},
		{"invalid UTF-8 in a name", `{"` + "\xff" + `":1}`, true},
		{"invalid UTF-8 in a name, nested deep", deep + `{"` + "\xff" + `":1}` + strings.Repeat("}", 40), true},
		{"invalid UTF-8 in a value", `{"s":"` + "\xff" + `"}`, true},
		{"invalid UTF-8 in a value with an escape", `{"s":"\u0061` + "\xff" + `"}`, true},
		{"a name sent twice", `{"a":1,"a":2}`, false},
	} {
		var v any
		require.NoError(t, json.Unmarshal([]byte(tc.sent), &v), tc.name)
		walk := holdWalk{data: []byte(tc.sent)}
		assert.False(t, walk.holds(v), tc.name)
		assert.Equal(t, tc.doubt, walk.doubt, tc.name)
	}
	for _, tc := range []struct {
		name, sent string
		v          any
	}{
		{"another value", `{"a":1}`, map[string]any{"a": 2.0}},
		{"another string", `{"a":"\u0062"}`, map[string]any{"a": "c"}},
		{"another name", `{"\u0061":1}`, map[string]any{"b": 1.0}},
		{"a name added", `{"a":1}`, map[string]any{"a": 1.0, "b": 1.0}},
	} {
		walk := holdWalk{data: []byte(tc.sent)}
		assert.False(t, walk.holds(tc.v), tc.name)
		assert.False(t, walk.doubt, tc.name)
	}
}

// FuzzArgumentsHoldMatchesDeepEqual holds argumentsHold to reflect.DeepEqual
// against the decode of what was sent, for any arguments json.Unmarshal
// accepts: on the decode itself and on copies of it changed once. It may
// answer false where they are equal, never true where they are not; and a
// false for the decode itself is one the bind settles by decoding, a doubt
// the walk noted or a name sent twice.
func FuzzArgumentsHoldMatchesDeepEqual(f *testing.F) {
	for _, s := range argumentsDiffCorpus(f) {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var want any
		if json.Unmarshal(data, &want) != nil {
			return
		}
		for change := range holdChanges {
			var v any
			require.NoError(t, json.Unmarshal(data, &v))
			if change != holdUnchanged {
				var changed bool
				if v, changed = changeOnce(v, change); !changed {
					continue
				}
			}
			walk := holdWalk{data: data}
			if walk.holds(v) {
				require.True(t, equalValues(want, v), "%q: argumentsHold answered true for a value that is not its decode (change %d)", data, change)
			} else if change == holdUnchanged {
				require.True(t, walk.doubt || namesRepeat(data), "%q: argumentsHold answered false for its decode, with no doubt noted and no name sent twice", data)
			}
		}
	})
}

// The changes changeOnce makes.
const (
	holdUnchanged = iota
	holdLeaf
	holdRetyped
	holdNameAdded
	holdNameRemoved
	holdChanges
)

// changeOnce makes change to v, a decode, in its first object or leaf in
// name order, and reports whether it found one to change.
func changeOnce(v any, change int) (any, bool) {
	switch x := v.(type) {
	case map[string]any:
		names := make([]string, 0, len(x))
		for name := range x {
			names = append(names, name)
		}
		slices.Sort(names)
		switch change {
		case holdNameAdded:
			x["\x00added"] = 1.0
			return x, true
		case holdNameRemoved:
			if len(names) == 0 {
				return x, false
			}
			delete(x, names[0])
			return x, true
		}
		for _, name := range names {
			if w, ok := changeOnce(x[name], change); ok {
				x[name] = w
				return x, true
			}
		}
		return x, false
	case []any:
		for i := range x {
			if w, ok := changeOnce(x[i], change); ok {
				x[i] = w
				return x, true
			}
		}
		return x, false
	}
	switch change {
	case holdLeaf:
		switch x := v.(type) {
		case float64:
			return x + 1, true
		case string:
			return x + "x", true
		case bool:
			return !x, true
		case nil:
			return "x", true
		}
	case holdRetyped:
		if x, ok := v.(float64); ok {
			return json.Number(strconv.FormatFloat(x, 'g', -1, 64)), true
		}
	}
	return v, false
}

// equalValues is reflect.DeepEqual for decodes, without its recursion through
// a cycle, which a decode cannot hold.
func equalValues(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || (x == nil) != (y == nil) || len(x) != len(y) {
			return false
		}
		for name, value := range x {
			other, found := y[name]
			if !found || !equalValues(value, other) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || (x == nil) != (y == nil) || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !equalValues(x[i], y[i]) {
				return false
			}
		}
		return true
	case float64, string, bool, nil:
		switch b.(type) {
		case float64, string, bool, nil:
			return a == b
		}
	}
	return false
}
