package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pbednarcik/flexmcp/internal/argsdecode"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type spelledInner struct {
	Location string `json:"location"`
}

type spelledEmbedded struct {
	Emb string `json:"emb"`
}

// spelledArgs has a field for every way a name can reach one.
type spelledArgs struct {
	User   string         `json:"user"`
	Key    string         `json:"key"`
	UserID string         `json:"UserID"`
	Inner  spelledInner   `json:"inner"`
	List   []spelledInner `json:"list"`
	Ptr    *spelledInner  `json:"ptr"`
	spelledEmbedded
}

// bindPaths binds arguments, JSON text, into a fresh T along each path
// BindArguments takes: RawArguments, Arguments as a json.RawMessage, and
// Arguments as a map, which is encoded again; and, on a call a hook may have
// seen whose sent bytes differ, Arguments changed to either.
func bindPaths[T any](t *testing.T, arguments string, paths ...string) map[string]T {
	t.Helper()
	if len(paths) == 0 {
		paths = []string{"raw", "rawmessage", "map", "changed-rawmessage", "changed-map"}
	}
	out := map[string]T{}
	for _, path := range paths {
		var r CallToolRequest
		switch path {
		case "raw":
			r.Params.RawArguments = json.RawMessage(arguments)
		case "rawmessage":
			r.Params.Arguments = json.RawMessage(arguments)
		case "map", "changed-map":
			var m map[string]any
			require.NoError(t, json.Unmarshal([]byte(arguments), &m))
			r.Params.Arguments = m
		case "changed-rawmessage":
			r.Params.Arguments = json.RawMessage(arguments)
		}
		if strings.HasPrefix(path, "changed-") {
			r.Params.RawArguments = json.RawMessage(`{"sent":0}`)
			r.Params.sent = r.Params.RawArguments
			argsdecode.MarkExposed(&r.Params)
		}
		var target T
		require.NoError(t, r.BindArguments(&target), "%s: %s", path, arguments)
		out[path] = target
	}
	return out
}

// BindArguments binds a field only from the member named as the field's
// JSON name is spelled, as input validation, the header check and the
// getters read it: a name that differs only by case, ASCII or not, is an
// unknown member, on every path. Mutants it catches: each of the helper's
// two callers back to json.Unmarshal: M1, the one that binds JSON text (the
// raw, rawmessage and changed-rawmessage paths), and M3, the one that binds a
// map (the map and changed-map paths).
func TestBindArgumentsMatchesNamesAsSpelled(t *testing.T) {
	for _, tc := range []struct {
		name, arguments string
		want            spelledArgs
		paths           []string
	}{
		{"exact first", `{"user":"alice","User":"mallory"}`, spelledArgs{User: "alice"}, nil},
		{"variant first", `{"User":"mallory","user":"alice"}`, spelledArgs{User: "alice"}, nil},
		{"variant alone", `{"User":"mallory"}`, spelledArgs{}, nil},
		{"upper case", `{"USER":"mallory"}`, spelledArgs{}, nil},
		{"Kelvin sign", "{\"\u212aey\":\"evil\"}", spelledArgs{}, nil},
		{"long s", "{\"u\u017fer\":\"mallory\"}", spelledArgs{}, nil},
		{"two variants", `{"UserID":"x","userid":"y"}`, spelledArgs{UserID: "x"}, nil},
		{"nested", `{"inner":{"location":"abc","Location":"toolong"}}`, spelledArgs{Inner: spelledInner{Location: "abc"}}, nil},
		{"slice element", `{"list":[{"Location":"toolong"}]}`, spelledArgs{List: []spelledInner{{}}}, nil},
		{"pointer", `{"ptr":{"Location":"toolong"}}`, spelledArgs{Ptr: &spelledInner{}}, nil},
		{"embedded", `{"Emb":"x"}`, spelledArgs{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for path, got := range bindPaths[spelledArgs](t, tc.arguments, tc.paths...) {
				assert.Equal(t, tc.want, got, "path %s", path)
			}
		})
	}
}

// rulesArgs has the fields encoding/json's other rules apply to.
type rulesArgs struct {
	User     string `json:"user"`
	N        int    `json:"n,string"`
	Untagged string
	Loose    string       `json:"loose,case:ignore"`
	Nullable string       `json:"nullable"`
	Inner    spelledInner `json:"inner"`
	spelledEmbedded
}

// Every other rule of encoding/json still holds for the bind: the last of
// duplicated names wins, an object whole, invalid UTF-8 becomes U+FFFD, the
// string option, an embedded struct's promoted fields, null, members no
// field takes ignored, an untagged field under its Go name only, and a field
// tagged case:ignore folds again. Mutant it catches: M4, the options without
// encoding/json's (the UTF-8 row).
func TestBindArgumentsKeepsEncodingJSONRules(t *testing.T) {
	for _, tc := range []struct {
		name, arguments string
		want            rulesArgs
	}{
		{"duplicate keeps the last", `{"user":"a","user":"b"}`, rulesArgs{User: "b"}},
		{"duplicate object keeps the last whole", `{"inner":{"location":"x"},"inner":{}}`, rulesArgs{}},
		{"invalid UTF-8", "{\"user\":\"\xff\"}", rulesArgs{User: "�"}},
		{"string option", `{"n":"7"}`, rulesArgs{N: 7}},
		{"embedded", `{"emb":"e"}`, rulesArgs{Emb: "e"}},
		{"null", `{"nullable":null}`, rulesArgs{}},
		{"unknown member", `{"zzz":1}`, rulesArgs{}},
		{"untagged under its Go name", `{"Untagged":"u"}`, rulesArgs{Untagged: "u"}},
		{"untagged not folded", `{"untagged":"u"}`, rulesArgs{}},
		{"case:ignore folds", `{"LOOSE":"L"}`, rulesArgs{Loose: "L"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for path, got := range bindPaths[rulesArgs](t, tc.arguments, "raw", "rawmessage", "changed-rawmessage") {
				assert.Equal(t, tc.want, got, "path %s", path)
			}
		})
	}
}

// Binding names as spelled costs what json.Unmarshal costs: the options are
// joined once. Mutants it catches: M6, the options joined per call; M7, a
// second decode to compare against.
func TestBindArgumentsAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	type item struct {
		ID   int      `json:"id"`
		Name string   `json:"name"`
		Tags []string `json:"tags"`
	}
	type complexArgs struct {
		Region string `json:"region"`
		Items  []item `json:"items"`
	}
	_, complexArguments := benchPayloadParams(t, "modern-complex.json")
	for _, tc := range []struct {
		name      string
		arguments []byte
		bind      func(r CallToolRequest) error
		decode    func(data []byte) error
	}{
		{"small", []byte(`{"region":"us-east-1"}`),
			func(r CallToolRequest) error {
				var a struct {
					Region string `json:"region"`
				}
				return r.BindArguments(&a)
			},
			func(data []byte) error {
				var a struct {
					Region string `json:"region"`
				}
				return json.Unmarshal(data, &a)
			}},
		{"complex", complexArguments,
			func(r CallToolRequest) error { var a complexArgs; return r.BindArguments(&a) },
			func(data []byte) error { var a complexArgs; return json.Unmarshal(data, &a) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := CallToolRequest{Params: CallToolParams{RawArguments: tc.arguments}}
			require.NoError(t, tc.bind(r))
			bind := testing.AllocsPerRun(200, func() { _ = tc.bind(r) })
			unmarshal := testing.AllocsPerRun(200, func() { _ = tc.decode(tc.arguments) })
			assert.LessOrEqual(t, bind, unmarshal, "allocations per bind of %s, against json.Unmarshal", tc.name)
		})
	}
}
