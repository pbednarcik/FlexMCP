package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// ratioTool is "t" with schema, whose ratio member it binds into a float64,
// as a typed handler does, and reads with GetFloat, as an untyped one does,
// answering "bound=<bound> getter=<getter>".
func ratioTool(schema string, onDemand bool) ServerTool {
	tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(schema))
	tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
	return ServerTool{
		Tool: tool,
		Handler: mcp.NewTypedToolHandler(func(_ context.Context, r mcp.CallToolRequest, a struct {
			Ratio float64 `json:"ratio"`
		}) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(fmt.Sprintf("bound=%v getter=%v", a.Ratio, r.GetFloat("ratio", -1))), nil
		}),
		ArgumentsOnDemand: onDemand,
	}
}

// ratioSchema types ratio with typ, a JSON Schema type, between 0 and 1, both
// open; an empty typ gives ratio no type.
func ratioSchema(typ string) string {
	typed := ""
	if typ != "" {
		typed = `"type":` + typ + `,`
	}
	return `{"type":"object","properties":{"ratio":{` + typed + `"exclusiveMinimum":0,"exclusiveMaximum":1}},"required":["ratio"]}`
}

// A number the schema types as number is judged as the float64 its handler
// binds and GetFloat reads, not only as its literal: 1e-400 is 0 and
// 0.99999999999999999999 is 1 there, so neither passes an open bound at 0 or
// at 1, also under a type that admits a string too. Mutant it catches: the
// literal judged alone.
func TestInputValidationNumberJudgedAsBound(t *testing.T) {
	for _, typ := range []string{`"number"`, `["number","string"]`} {
		for _, ratio := range []string{`1e-400`, `0.99999999999999999999`} {
			for _, onDemand := range []bool{false, true} {
				for _, task := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/onDemand=%v/task=%v", typ, ratio, onDemand, task), func(t *testing.T) {
						srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithTaskCapabilities(true, true, true), WithInputSchemaValidation())
						srv.AddTools(ratioTool(ratioSchema(typ), onDemand))
						got := bindCall(t, srv, `{"ratio":`+ratio+`}`, task)
						assert.Contains(t, got, "refused: input schema validation failed: /ratio: exclusive", "ratio %s ran", ratio)
					})
				}
			}
		}
	}
}

// A number whose float64 stays within the bounds passes, judged as written
// and as bound: a literal past 15 digits that rounds to a float64 inside.
func TestInputValidationNumberJudgedAsBoundPasses(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		t.Run(fmt.Sprintf("onDemand=%v", onDemand), func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
			srv.AddTools(ratioTool(ratioSchema(`"number"`), onDemand))
			assert.Equal(t, "bound=0.5 getter=0.5", bindCall(t, srv, `{"ratio":0.50000000000000000001}`, false))
		})
	}
}

// validationPath is one path a call is validated on: the options that make
// a server validate on it, and how the tool reads and the call is sent.
type validationPath struct {
	name           string
	options        []ServerOption
	onDemand, task bool
}

// validationPaths are the paths a call is validated on: with no hook and
// under a no-op before-call or before-any hook, before the middleware chain
// and inside it, at once and on demand, synchronous and as a task.
func validationPaths() []validationPath {
	var paths []validationPath
	for _, hook := range append([]string{"none"}, beforeHooks...) {
		for _, inChain := range []bool{false, true} {
			for _, onDemand := range []bool{false, true} {
				for _, task := range []bool{false, true} {
					options := []ServerOption{WithToolCapabilities(false), WithTaskCapabilities(true, true, true)}
					if inChain {
						options = append(options, WithInputValidationInsideMiddleware())
					} else {
						options = append(options, WithInputSchemaValidation())
					}
					if hook != "none" {
						hooks := &Hooks{}
						addBeforeHook(hooks, hook, func(context.Context, any, *mcp.CallToolRequest) {})
						options = append(options, WithHooks(hooks))
					}
					paths = append(paths, validationPath{
						name:    fmt.Sprintf("hook=%s/inChain=%v/onDemand=%v/task=%v", hook, inChain, onDemand, task),
						options: options, onDemand: onDemand, task: task,
					})
				}
			}
		}
	}
	return paths
}

// racePaths returns paths, or under the race detector, whose instrumentation
// makes a walk many times dearer, two of them that between them take each
// value of each setting: no hook and none of the others, and a before-any
// hook inside the middleware, the arguments decoded on demand, on a task.
// Every path runs without the detector.
func racePaths(paths []validationPath) []validationPath {
	if !raceEnabled || len(paths) != 24 {
		return paths
	}
	return []validationPath{paths[0], paths[23]}
}

// underRace returns n, or small under the race detector: a test's full size
// runs without it, and under it a smaller one still drives the same code.
func underRace(n, small int) int {
	if raceEnabled {
		return small
	}
	return n
}

// A member no schema types is judged as written and as the float64 its
// handler binds and GetFloat reads, as one typed as number is: 1e-400 is 0
// and fails an exclusiveMinimum of 0, 0.99999999999999999999 is 1 and fails
// an exclusiveMaximum of 1, 0.0999999999999999999 is 0.1 and fails a maximum
// of 0.09999999999999999995, and 9007199254740993 is 2^53 and fails a
// minimum or a multipleOf 3 that its literal meets. Judged as written too,
// since an integer field binds it whole, 9007199254740993 fails a maximum of
// 2^53, and passes a maximum of itself, binding 2^53 into the float64. On
// every validation path (validationPaths). Mutants it catches: an untyped
// number judged as written alone (the first five run), or as its float64
// alone (2^53+1 passes a maximum of 2^53).
func TestInputValidationUntypedNumberJudgedAsBound(t *testing.T) {
	const refused = "refused: input schema validation failed: /ratio: "
	legs := []struct {
		keyword, ratio, want string
	}{
		{`"exclusiveMinimum":0`, "1e-400", refused + "exclusiveMinimum"},
		{`"exclusiveMaximum":1`, "0.99999999999999999999", refused + "exclusiveMaximum"},
		{`"maximum":0.09999999999999999995`, "0.0999999999999999999", refused + "maximum"},
		{`"minimum":9007199254740993`, "9007199254740993", refused + "minimum"},
		{`"multipleOf":3`, "9007199254740993", refused + "multipleOf"},
		{`"maximum":9007199254740992`, "9007199254740993", refused + "maximum"},
		{`"maximum":9007199254740993`, "9007199254740993", "bound=9.007199254740992e+15 getter=9.007199254740992e+15"},
	}
	for _, l := range legs {
		for _, p := range validationPaths() {
			t.Run(l.keyword+"/"+l.ratio+"/"+p.name, func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", p.options...)
				srv.AddTools(ratioTool(`{"type":"object","properties":{"ratio":{`+l.keyword+`}},"required":["ratio"]}`, p.onDemand))
				got := bindCall(t, srv, `{"ratio":`+l.ratio+`}`, p.task)
				if strings.HasPrefix(l.want, refused) {
					assert.True(t, strings.HasPrefix(got, l.want), "ratio %s under %s ran or was refused for another reason: %s", l.ratio, l.keyword, got)
					return
				}
				assert.Equal(t, l.want, got)
			})
		}
	}
}

// unionTool is "t" with schema, which binds ratio and xs into float64s and
// id and ids into int64s, as a typed handler does, answering what it bound.
func unionTool(schema string, onDemand bool) ServerTool {
	tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(schema))
	tool.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
	return ServerTool{
		Tool: tool,
		Handler: mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a struct {
			Ratio float64   `json:"ratio"`
			ID    int64     `json:"id"`
			Xs    []float64 `json:"xs"`
			IDs   []int64   `json:"ids"`
		}) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(fmt.Sprintf("ratio=%v id=%v xs=%v ids=%v", a.Ratio, a.ID, a.Xs, a.IDs)), nil
		}),
		ArgumentsOnDemand: onDemand,
	}
}

// dynamicAnchored is a schema whose ratio reaches, through $dynamicRef, an
// anchor compiled to type integer, which the root's anchor, keywords, wins
// while the value is validated.
func dynamicAnchored(keywords string) string {
	return `{"$id":"https://example.com/root","type":"object","properties":{"ratio":{"$ref":"list"}},` +
		`"$defs":{"t":{"$dynamicAnchor":"T",` + keywords + `},` +
		`"list":{"$id":"list","$dynamicRef":"#T","$defs":{"d":{"$dynamicAnchor":"T","type":"integer"}}}}}`
}

// A number is judged as written alone only when one schema it must pass
// restricts it to integer, or every branch of an alternative does. One
// branch of an alternative that does, or a schema that applies only at
// times, restricts nothing, so 1e-400, which is 0 as its float64, fails an
// exclusiveMinimum of 0 beside an integer branch of anyOf or oneOf, under
// if, then without else, contains, unevaluatedProperties, unevaluatedItems
// or dependentSchemas that type it integer, in a draft-04 items array,
// through allOf or a reference to such an alternative, and in the number
// variant of a discriminated union; 0.99999999999999999999, 1 as its float64,
// fails an exclusiveMaximum of 1 under a type list of integer and number,
// beside an additionalProperties of integer when properties or
// patternProperties name it, beside an additionalItems or items of integer
// when a tuple holds it, beside an integer member or item judged before it,
// and under a $dynamicRef or $recursiveRef compiled to an integer target that
// the value's anchor overrides. A whole number past 2^53 is judged as its
// float64 there too: 9007199254740993, 2^53 as its float64, fails the union's
// number variant and an anyOf whose integer branch it does not meet;
// 9007199254740995 fails a maximum of itself under the dynamic reference,
// typed integer below a $recursiveRef or a $dynamicRef, which restricts
// nothing below it, and behind a loop of $ref and allOf in one branch of
// anyOf, which restricts nothing either; and 0.99999999999999999999 fails an
// exclusiveMaximum of 1 in a number branch beside a loop back to the
// schema, entered by a $ref alone or beside a type; 1e-400 fails an
// exclusiveMinimum of 0 in a draft-07 branch typed string beside a $ref,
// which the validator reads alone, beside an integer branch, or beside a
// member that one branch of anyOf types integer and the other does not name,
// and 0.99999999999999999999 fails an exclusiveMaximum of 1 under
// additionalProperties beside a key a pattern types integer. On every
// validation path. Mutants it catches: integer restriction taken from any
// schema that may apply; a type list holding number taken as integer;
// additionalProperties beside a named member; additionalItems inside the
// tuple, items over prefixItems; then without else; a dynamic or recursive
// reference followed as compiled; an answer shared between members or items;
// a step around a loop taken as restricting, through a $ref alone or not;
// keys told apart by no pattern; a branch that cannot name the member left
// out of its alternative (each runs).
func TestInputValidationIntegerBranchRestrictsNothing(t *testing.T) {
	union := `{"type":"object","oneOf":[` +
		`{"properties":{"kind":{"const":"a"},"ratio":{"type":"integer"}},"required":["kind"]},` +
		`{"properties":{"kind":{"const":"b"},"ratio":{"type":"number","exclusiveMinimum":%s}},"required":["kind"]}]}`
	const (
		one   = "0.99999999999999999999"
		under = `{"exclusiveMaximum":1}`
		whole = `{"type":"integer"}`
		cfg   = `"cfg":{"properties":{"ratio":{}}}`
		ratio = `{"ratio":` + one + `}`
		loop  = `{"$defs":{"X":{"type":"integer","anyOf":[{"$ref":"#/$defs/Y"},{"minimum":0}]},"Y":{"$ref":"#/$defs/X","properties":{"a":{}}}},`
	)
	fill := make([]string, 70)
	for i := range fill {
		fill[i] = `"^a` + strconv.Itoa(i) + `_":` + whole
	}
	seventy := strings.Join(fill, ",")
	cases := []struct {
		name, schema, arguments string
	}{
		{"anyOf",
			`{"type":"object","properties":{"ratio":{"anyOf":[{"type":"integer","minimum":5},{"exclusiveMinimum":0}]}}}`,
			`{"ratio":1e-400}`},
		{"oneOf",
			`{"type":"object","properties":{"ratio":{"oneOf":[{"type":"integer","minimum":5},{"type":"number","exclusiveMinimum":0}]}}}`,
			`{"ratio":1e-400}`},
		{"if",
			`{"type":"object","properties":{"ratio":{"if":{"type":"integer"},"then":{"minimum":1},"else":{"exclusiveMinimum":0}}}}`,
			`{"ratio":1e-400}`},
		{"then",
			`{"type":"object","properties":{"ratio":{"if":{"const":7},"then":{"type":"integer"},"else":{"exclusiveMinimum":0}}}}`,
			`{"ratio":1e-400}`},
		{"then without else",
			`{"type":"object","properties":{"ratio":{"if":{"minimum":5},"then":{"type":"integer"},"exclusiveMaximum":1}}}`,
			`{"ratio":` + one + `}`},
		{"contains",
			`{"type":"object","properties":{"xs":{"type":"array","contains":{"type":"integer"},"items":{"exclusiveMinimum":0}}}}`,
			`{"xs":[1,1e-400]}`},
		{"unevaluatedProperties",
			`{"type":"object","allOf":[{"properties":{"ratio":{"exclusiveMinimum":0}}}],"unevaluatedProperties":{"type":"integer"}}`,
			`{"ratio":1e-400}`},
		{"unevaluatedItems",
			`{"type":"object","properties":{"xs":{"type":"array","prefixItems":[{"exclusiveMinimum":0}],"unevaluatedItems":{"type":"integer"}}}}`,
			`{"xs":[1e-400]}`},
		{"dependentSchemas",
			`{"type":"object","properties":{"ratio":{"exclusiveMinimum":0}},"dependentSchemas":{"kind":{"properties":{"ratio":{"type":"integer"}}}}}`,
			`{"ratio":1e-400}`},
		{"draft-04 items",
			`{"$schema":"http://json-schema.org/draft-04/schema#","type":"object","properties":{"xs":{"type":"array","items":[{"anyOf":[{"type":"integer","minimum":5},{"minimum":0,"exclusiveMinimum":true}]}]}}}`,
			`{"xs":[1e-400]}`},
		{"patternProperties in anyOf",
			`{"type":"object","patternProperties":{"^ra":{"exclusiveMinimum":0}},"anyOf":[{"patternProperties":{"^rat":{"type":"integer"}}},{"required":["ratio"]}]}`,
			`{"ratio":1e-400}`},
		{"allOf of anyOf",
			`{"type":"object","properties":{"ratio":{"allOf":[{"anyOf":[{"type":"integer","minimum":5},{"exclusiveMinimum":0}]}]}}}`,
			`{"ratio":1e-400}`},
		{"ref to oneOf",
			`{"type":"object","$defs":{"r":{"oneOf":[{"type":"integer","minimum":5},{"exclusiveMinimum":0}]}},"properties":{"ratio":{"$ref":"#/$defs/r"}}}`,
			`{"ratio":1e-400}`},
		{"union", fmt.Sprintf(union, "0"), `{"kind":"b","ratio":1e-400}`},
		{"union past 2^53", fmt.Sprintf(union, "9007199254740992"), `{"kind":"b","ratio":9007199254740993}`},
		{"anyOf past 2^53",
			`{"type":"object","properties":{"ratio":{"anyOf":[{"type":"integer","maximum":0},{"exclusiveMinimum":9007199254740992}]}}}`,
			`{"ratio":9007199254740993}`},
		{"type list of integer and number",
			`{"type":"object","properties":{"ratio":{"type":["integer","number"],"exclusiveMaximum":1}}}`,
			`{"ratio":` + one + `}`},
		{"properties beside additionalProperties",
			`{"type":"object","properties":{"ratio":{"exclusiveMaximum":1}},"additionalProperties":{"type":"integer"}}`,
			`{"ratio":` + one + `}`},
		{"patternProperties beside additionalProperties",
			`{"type":"object","patternProperties":{"^ratio$":{"exclusiveMaximum":1}},"additionalProperties":{"type":"integer"}}`,
			`{"ratio":` + one + `}`},
		{"draft 2019-09 tuple beside additionalItems",
			`{"$schema":"https://json-schema.org/draft/2019-09/schema","type":"object","properties":{"xs":{"type":"array","items":[{"exclusiveMaximum":1}],"additionalItems":{"type":"integer"}}}}`,
			`{"xs":[` + one + `]}`},
		{"prefixItems beside items",
			`{"type":"object","properties":{"xs":{"type":"array","prefixItems":[{"exclusiveMaximum":1}],"items":{"type":"integer"}}}}`,
			`{"xs":[` + one + `]}`},
		{"after an integer item",
			`{"type":"object","properties":{"xs":{"type":"array","prefixItems":[{"type":"integer"},{"exclusiveMaximum":1}]}}}`,
			`{"xs":[9007199254740995,` + one + `]}`},
		{"beside an integer member",
			`{"type":"object","properties":{"id":{"type":"integer"},"ratio":{"exclusiveMaximum":1}}}`,
			`{"id":9007199254740995,"ratio":` + one + `}`},
		{"dynamicRef to number", dynamicAnchored(`"type":"number","exclusiveMaximum":1`), `{"ratio":` + one + `}`},
		{"dynamicRef to number past 2^53",
			dynamicAnchored(`"type":"number","maximum":9007199254740995`),
			`{"ratio":9007199254740995}`},
		{"dynamicRef untyped", dynamicAnchored(`"exclusiveMaximum":1`), `{"ratio":` + one + `}`},
		{"recursiveRef", `{"$schema":"https://json-schema.org/draft/2019-09/schema","$id":"https://example.com/root","$recursiveAnchor":true,"type":["object","number"],"exclusiveMaximum":1,` +
			`"properties":{"ratio":{"$ref":"list#/$defs/item"}},"$defs":{"list":{"$id":"list","$recursiveAnchor":true,"type":"integer","$defs":{"item":{"$recursiveRef":"#"}}}}}`, `{"ratio":` + one + `}`},
		{"integer below a recursiveRef", `{"$schema":"https://json-schema.org/draft/2019-09/schema","$recursiveAnchor":true,"type":"object",` +
			`"properties":{"id":{"type":"integer","maximum":9007199254740995},"a":{"$recursiveRef":"#"}}}`, `{"a":{"a":{"id":9007199254740995}}}`},
		{"integer below a dynamicRef", `{"$dynamicAnchor":"node","type":"object","properties":{"id":{"type":"integer","maximum":9007199254740995},"a":{"$dynamicRef":"#node"}}}`,
			`{"a":{"a":{"id":9007199254740995}}}`},
		{"loop with a number exit", `{"$defs":{"S":{"anyOf":[{"type":"number","exclusiveMaximum":1},{"$ref":"#/$defs/S2"}]},"S2":{"$ref":"#/$defs/S"}},` +
			`"type":"object","properties":{"ratio":{"$ref":"#/$defs/S2"}}}`, `{"ratio":` + one + `}`},
		{"unmatched key beside a pattern",
			`{"type":"object","patternProperties":{"^i":{"type":"integer"}},"additionalProperties":{"exclusiveMaximum":1}}`,
			`{"id":9007199254740995,"ratio":` + one + `}`},
		{"loop with a number exit entered beside a type", `{"$defs":{"S":{"anyOf":[{"type":"number","exclusiveMaximum":1},{"$ref":"#/$defs/S2"}]},"S2":{"$ref":"#/$defs/S","type":"number"}},` +
			`"type":"object","properties":{"ratio":{"$ref":"#/$defs/S2"}}}`, `{"ratio":` + one + `}`},
		{"draft-07 branch typed string beside a ref", `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","definitions":{"n":{"exclusiveMinimum":0}},` +
			`"properties":{"ratio":{"anyOf":[{"$ref":"#/definitions/n","type":"string"},{"type":"integer","minimum":5}]}}}`, `{"ratio":1e-400}`},
		{"member one branch names",
			`{"type":"object","properties":{"ratio":{"exclusiveMinimum":0}},"anyOf":[{"properties":{"ratio":{"type":"integer"}}},{"required":["ratio"]}]}`,
			`{"ratio":1e-400}`},
		{"unnamed member one branch types integer", `{"type":"object","additionalProperties":{"exclusiveMinimum":0},` +
			`"anyOf":[{"additionalProperties":{"type":"integer"}},{"additionalProperties":{"type":"number"}}]}`, `{"ratio":1e-400}`},
		{"item one branch types integer", `{"type":"object","properties":{"xs":{"items":{"exclusiveMinimum":0},` +
			`"anyOf":[{"items":{"type":"integer"}},{"items":{"type":"number"}}]}}}`, `{"xs":[1e-400]}`},
		{"loop of $ref and allOf behind a branch", `{"$defs":{"A":{"allOf":[{"$ref":"#/$defs/B"}]},"B":{"type":"integer","allOf":[{"$ref":"#/$defs/A"}]}},` +
			`"type":"object","properties":{"id":{"anyOf":[{"$ref":"#/$defs/A"},{"type":"integer"}],"maximum":9007199254740995}}}`, `{"id":9007199254740995}`},
		{"pattern of an applied schema",
			`{"$defs":{"M":{"patternProperties":{"^r":` + under + `},"additionalProperties":` + whole + `}},"type":"object","allOf":[{"$ref":"#/$defs/M"}]}`, ratio},
		{"pattern of the second of two mixins",
			`{"type":"object","allOf":[{"patternProperties":{"^zz":{}}},{"patternProperties":{"^r":` + under + `},"additionalProperties":` + whole + `}]}`, ratio},
		{"own pattern beside an applied one",
			`{"type":"object","patternProperties":{"^r":` + under + `},"additionalProperties":` + whole + `,"allOf":[{"patternProperties":{"^zz":{}}}]}`, ratio},
		{"pattern of the first of two terms", `{"type":"object","properties":{"m":{"patternProperties":{"^zz":{}}}},` +
			`"patternProperties":{"^m":{"patternProperties":{"^r":` + under + `},"additionalProperties":` + whole + `}}}`, `{"m":` + ratio + `}`},
		{"pattern of the second of two terms", `{"type":"object","properties":{"m":{"patternProperties":{"^r":` + under + `},` +
			`"additionalProperties":` + whole + `}},"patternProperties":{"^m":{"patternProperties":{"^zz":{}}}}}`, `{"m":` + ratio + `}`},
		{"71st pattern",
			`{"type":"object","patternProperties":{` + seventy + `,"^r":` + under + `},"additionalProperties":` + whole + `}`, ratio},
		{"71st pattern for a key another schema names",
			`{"type":"object","properties":{` + cfg + `},"patternProperties":{` + seventy + `,"^r":` + under + `},"additionalProperties":` + whole + `}`, ratio},
		{"second pattern for a key another schema names",
			`{"type":"object","properties":{` + cfg + `},"patternProperties":{"^a":` + whole + `,"^r":` + under + `},"additionalProperties":` + whole + `}`, ratio},
		{"pattern for a key an applied schema names",
			`{"type":"object","allOf":[{"properties":{"ratio":{}}}],"patternProperties":{"^r":` + under + `},"additionalProperties":` + whole + `}`, ratio},
		{"second pattern for a key an applied schema names", `{"type":"object","allOf":[{"properties":{"ratio":{}}}],` +
			`"patternProperties":{"^a":` + whole + `,"^r":` + under + `},"additionalProperties":` + whole + `}`, ratio},
		{"alternative two members up", `{"type":"object","properties":{"p":{"allOf":[{"properties":{"o":{"properties":{"ratio":` + under + `}}}}],` +
			`"anyOf":[{"properties":{"o":{"properties":{"ratio":` + whole + `}}}},{"properties":{"o":{"maxProperties":9}}}]}}}`, `{"p":{"o":` + ratio + `}}`},
		{"loop entered by a ref with keywords of its own", loop +
			`"type":"object","properties":{"id":{"$ref":"#/$defs/Y","minimum":9007199254740993},"zz":{"$ref":"#/$defs/X"}}}`, `{"id":9007199254740993}`},
	}
	for _, c := range cases {
		for _, p := range validationPaths() {
			t.Run(c.name+"/"+p.name, func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", p.options...)
				srv.AddTools(unionTool(c.schema, p.onDemand))
				got := bindCall(t, srv, c.arguments, p.task)
				assert.True(t, strings.HasPrefix(got, "refused: input schema validation failed: "), "%s ran or was refused for another reason: %s", c.arguments, got)
			})
		}
	}
}

// A number one schema it must pass restricts to integer, or every branch of
// an alternative, stays exact, whatever else applies to it: by its own type,
// a type list of integer and null, a reference, allOf, an untyped allOf
// beside its own integer type, a reference inside allOf, the object's allOf,
// every branch of the object's anyOf or oneOf, the object's then and else,
// patternProperties, additionalProperties, every branch of anyOf or of
// oneOf, then and else alike, every branch that can hold a number (integer
// or null, as Pydantic writes Optional[int], integer or string, integer or
// a type list of string and null, then integer and else string), integer,
// allOf, anyOf or items of integer beside a $ref, a key a pattern matches
// beside one it does not, additionalProperties or a pattern for a key
// another schema names, a mixin's additionalProperties beside a named
// member, a draft-07 $ref to integer beside type number, which the
// validator reads alone, or beside then and else that
// lead back to it, a draft 2019-09 $ref beside then and else, which it reads
// with them, a draft 2020-12 resource inside a draft-07 schema, and as an
// item by items, prefixItems, items past prefixItems, a draft-07 tuple's
// additionalItems, a draft-04 tuple or a draft-07 items schema, and at every
// level of a recursive schema, 9007199254740995 passes a maximum of itself,
// though its float64 is 9007199254740996, and binds whole into an int64. On
// every validation path. Mutants it catches: integer restriction read from
// the member's own schema alone (the reference and allOf legs are refused);
// an alternative, or oneOf, taken as unrestricted, on the number or on the
// object holding it; a branch that holds no number counted against the
// others; $ref read beside other keywords in every draft, or alone in every
// draft, or its siblings taken as steps of a loop; a $ref with types,
// allOf, anyOf or items beside it taken for its target; keys told apart by
// no pattern; a key's patterns or additionalProperties left unread where
// another schema names it; items taken as unrestricted; an answer shared
// across steps of a recursive schema (each is refused).
func TestInputValidationIntegerTypedThroughEverySchemaStaysExact(t *testing.T) {
	const big = "9007199254740995"
	const maximum = `"maximum":` + big
	const integer = `{"type":"integer",` + maximum + `}`
	eight := `{"type":"object","properties":{"id":{` + maximum + `}},"allOf":[` + each(8, func(i string) string { return `{"properties":{"m` + i + `":{}}}` }) + `,`
	for _, c := range []struct{ name, schema, arguments, want string }{
		{"type", `{"type":"object","properties":{"id":` + integer + `}}`, "", ""},
		{"type list with null", `{"type":"object","properties":{"id":{"type":["integer","null"],` + maximum + `}}}`, "", ""},
		{"ref", `{"type":"object","$defs":{"i":{"type":"integer"}},"properties":{"id":{"$ref":"#/$defs/i",` + maximum + `}}}`, "", ""},
		{"allOf", `{"type":"object","properties":{"id":{"allOf":[{"type":"integer"}],` + maximum + `}}}`, "", ""},
		{"integer beside an untyped allOf", `{"type":"object","properties":{"id":{"type":"integer","allOf":[{"minimum":0}],` + maximum + `}}}`, "", ""},
		{"ref in allOf", `{"type":"object","$defs":{"i":{"type":"integer"}},"properties":{"id":{"allOf":[{"$ref":"#/$defs/i"}],` + maximum + `}}}`, "", ""},
		{"object allOf", `{"type":"object","allOf":[{"properties":{"id":{"type":"integer"}}}],"properties":{"id":{` + maximum + `}}}`, "", ""},
		{"object anyOf", `{"type":"object","anyOf":[{"properties":{"id":{"type":"integer","minimum":0}}},{"properties":{"id":{"type":"integer","maximum":-1}}}],"properties":{"id":{` + maximum + `}}}`, "", ""},
		{"object oneOf", `{"type":"object","oneOf":[{"properties":{"id":{"type":"integer","minimum":0}}},{"properties":{"id":{"type":"integer","maximum":-1}}}],"properties":{"id":{` + maximum + `}}}`, "", ""},
		{"object then and else", `{"type":"object","if":{"required":["id"]},"then":{"properties":{"id":{"type":"integer"}}},"else":{"properties":{"id":{"type":"integer"}}},"properties":{"id":{` + maximum + `}}}`, "", ""},
		{"patternProperties", `{"type":"object","patternProperties":{"^i":{"type":"integer"}},"properties":{"id":{` + maximum + `}}}`, "", ""},
		{"additionalProperties", `{"type":"object","additionalProperties":` + integer + `}`, "", ""},
		{"every anyOf branch", `{"type":"object","properties":{"id":{"anyOf":[{"type":"integer","minimum":0},{"type":"integer","maximum":-1}],` + maximum + `}}}`, "", ""},
		{"every oneOf branch", `{"type":"object","properties":{"id":{"oneOf":[{"type":"integer","minimum":0},{"type":"integer","maximum":-1}],` + maximum + `}}}`, "", ""},
		{"then and else", `{"type":"object","properties":{"id":{"if":{"minimum":0},"then":{"type":"integer"},"else":{"type":"integer"},` + maximum + `}}}`, "", ""},
		{"anyOf of integer and null", `{"type":"object","properties":{"id":{"anyOf":[` + integer + `,{"type":"null"}]}}}`, "", ""},
		{"anyOf of integer and string", `{"type":"object","properties":{"id":{"anyOf":[` + integer + `,{"type":"string"}]}}}`, "", ""},
		{"oneOf of integer and string or null", `{"type":"object","properties":{"id":{"oneOf":[{"type":"integer"},{"type":["string","null"]}],` + maximum + `}}}`, "", ""},
		{"then integer, else string", `{"type":"object","properties":{"id":{"if":{"type":"integer"},"then":{"type":"integer"},"else":{"type":"string"},` + maximum + `}}}`, "", ""},
		{"draft-07 ref to integer beside type number", `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","definitions":{"i":` + integer + `},` +
			`"properties":{"id":{"$ref":"#/definitions/i","type":"number"}}}`, "", ""},
		{"draft 2019-09 ref beside then and else", `{"$schema":"https://json-schema.org/draft/2019-09/schema","type":"object","$defs":{"n":{` + maximum + `}},` +
			`"properties":{"id":{"$ref":"#/$defs/n","if":{"minimum":0},"then":{"type":"integer"},"else":{"type":"integer"}}}}`, "", ""},
		{"integer beside a ref", `{"type":"object","$defs":{"n":{"minimum":0}},"properties":{"id":{"$ref":"#/$defs/n","type":"integer",` + maximum + `}}}`, "", ""},
		{"anyOf beside a ref", `{"type":"object","$defs":{"n":{"minimum":0}},"properties":{"id":{"$ref":"#/$defs/n","anyOf":[{"type":"integer"},{"type":"integer","minimum":1}],` + maximum + `}}}`, "", ""},
		{"pattern beside an unmatched key", `{"type":"object","patternProperties":{"^i":` + integer + `},"additionalProperties":{"minimum":0}}`, `{"id":` + big + `,"ratio":1e-400}`, ""},
		{"allOf beside a ref", `{"type":"object","$defs":{"n":{"minimum":0}},"properties":{"id":{"$ref":"#/$defs/n","allOf":[{"type":"integer"}],` + maximum + `}}}`, "", ""},
		{"additionalProperties for a key another schema names", `{"type":"object","properties":{"o":{"type":"object","additionalProperties":` + integer + `},"x":{"properties":{"id":{}}}}}`,
			`{"o":{"id":` + big + `}}`, "ids=[]"},
		{"pattern for a key another schema names", `{"type":"object","properties":{"o":{"type":"object","patternProperties":{"^i":` + integer + `}},"x":{"properties":{"id":{}}}}}`,
			`{"o":{"id":` + big + `}}`, "ids=[]"},
		{"mixin's additionalProperties beside a named key", `{"type":"object","allOf":[{"additionalProperties":` + integer + `}],"properties":{"id":{` + maximum + `}}}`, "", ""},
		{"mixin's pattern beside a named key", `{"type":"object","allOf":[{"patternProperties":{"^i":` + integer + `}}],"properties":{"id":{` + maximum + `}}}`, "", ""},
		{"draft-07 ref beside then and else back to it", `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","definitions":{"i":` + integer + `,` +
			`"x":{"allOf":[{"$ref":"#/definitions/d"}]},"d":{"$ref":"#/definitions/i","if":{},"then":{"$ref":"#/definitions/x"},"else":{"$ref":"#/definitions/x"}}},` +
			`"properties":{"id":{"$ref":"#/definitions/x"}}}`, "", ""},
		{"draft 2020-12 resource in draft-07", `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"id":{"$id":"https://example.com/new",` +
			`"$schema":"https://json-schema.org/draft/2020-12/schema","$defs":{"n":{` + maximum + `}},"$ref":"#/$defs/n","if":{"minimum":0},"then":{"type":"integer"},"else":{"type":"integer"}}}}`, "", ""},
		{"items", `{"type":"object","properties":{"ids":{"type":"array","items":` + integer + `}}}`, `{"ids":[` + big + `]}`, "ids=[" + big + "]"},
		{"prefixItems", `{"type":"object","properties":{"ids":{"type":"array","prefixItems":[` + integer + `]}}}`, `{"ids":[` + big + `]}`, "ids=[" + big + "]"},
		{"items past prefixItems", `{"type":"object","properties":{"ids":{"type":"array","prefixItems":[{}],"items":` + integer + `}}}`, `{"ids":[1,` + big + `]}`, "ids=[1 " + big + "]"},
		{"draft-07 additionalItems", `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"ids":{"type":"array","items":[{}],"additionalItems":` + integer + `}}}`, `{"ids":[1,` + big + `]}`, "ids=[1 " + big + "]"},
		{"draft-04 tuple", `{"$schema":"http://json-schema.org/draft-04/schema#","type":"object","properties":{"ids":{"type":"array","items":[` + integer + `]}}}`, `{"ids":[` + big + `]}`, "ids=[" + big + "]"},
		{"items beside a ref", `{"type":"object","$defs":{"a":{"type":"array"}},"properties":{"ids":{"$ref":"#/$defs/a","items":` + integer + `}}}`, `{"ids":[` + big + `]}`, "ids=[" + big + "]"},
		{"draft-07 items", `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"ids":{"type":"array","items":` + integer + `}}}`, `{"ids":[` + big + `]}`, "ids=[" + big + "]"},
		{"recursive", `{"$defs":{"n":{"type":"object","properties":{"id":` + integer + `,"a":{"$ref":"#/$defs/n"}}}},"$ref":"#/$defs/n"}`, `{"id":` + big + `,"a":{"a":{"id":` + big + `}}}`, ""},
		{"the ninth of nine mixins", eight + `{"properties":{"id":{"type":"integer"}}}]}`, "", ""},
		{"a ninth mixin's additionalProperties", eight + `{"additionalProperties":{"type":"integer"}}]}`, "", ""},
		{"a ninth mixin's pattern", eight + `{"patternProperties":{"^i":{"type":"integer"}}}]}`, "", ""},
		{"a ninth mixin's own mixin", eight + `{"allOf":[{"properties":{"id":{"type":"integer"}}}]}]}`, "", ""},
		{"object a pattern's schema types", `{"type":"object","patternProperties":{"^t":{"type":"object","properties":{"id":` + integer + `}}}}`,
			`{"t":{"id":` + big + `}}`, "ids=[]"},
		{"additionalProperties of a mixin's mixin", `{"$defs":{"M1":{"allOf":[{"$ref":"#/$defs/M2"}]},"M2":{"additionalProperties":` + integer + `}},` +
			`"type":"object","allOf":[{"$ref":"#/$defs/M1"}]}`, `{"n":` + big + `}`, "ids=[]"},
		{"pattern of a mixin's mixin", `{"$defs":{"M1":{"allOf":[{"$ref":"#/$defs/M2"}]},"M2":{"patternProperties":{"^n":` + integer + `}}},` +
			`"type":"object","allOf":[{"$ref":"#/$defs/M1"}]}`, `{"n":` + big + `}`, "ids=[]"},
	} {
		arguments, want := c.arguments, "ratio=0 id="+big+" xs=[] ids=[]"
		if arguments == "" {
			arguments = `{"id":` + big + `}`
		}
		if c.want != "" {
			want = "ratio=0 id=0 xs=[] " + c.want
		}
		for _, p := range validationPaths() {
			t.Run(c.name+"/"+p.name, func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", p.options...)
				srv.AddTools(unionTool(c.schema, p.onDemand))
				assert.Equal(t, want, bindCall(t, srv, arguments, p.task))
			})
		}
	}
}

// Tool schemas with an optional or nullable model, as generators write them:
// Pydantic v2 (Optional[Model] as anyOf of a $ref and null, Union[str,
// Model], dict[str, Optional[Model]], a list of the model and the model
// itself), OpenAPI 3.1 (oneOf of a $ref and null, a list of oneOf of string
// and the model, a type list of object and null) and zod-to-json-schema (a
// draft-07 anyOf of an inline object and null). Each model types id and
// ref_id int64, up to 2^63-1, and tags a set of integers.
const (
	pydanticOptional = `{"$defs":{"Order":{"type":"object","title":"Order","properties":{"id":{"type":"integer","minimum":0,"maximum":9223372036854775807,"title":"Id"},` +
		`"tags":{"type":"array","items":{"type":"integer"},"uniqueItems":true,"title":"Tags"},"ref_id":{"type":"integer","minimum":0,"maximum":9223372036854775807}},"required":["id"]}},` +
		`"type":"object","properties":{"order":{"anyOf":[{"$ref":"#/$defs/Order"},{"type":"null"}],"default":null},"orders":{"type":"array","items":{"$ref":"#/$defs/Order"}},` +
		`"main":{"$ref":"#/$defs/Order"},"label":{"anyOf":[{"type":"string"},{"$ref":"#/$defs/Order"}]},` +
		`"by_key":{"type":"object","additionalProperties":{"anyOf":[{"$ref":"#/$defs/Order"},{"type":"null"}]}}}}`
	openAPINullable = `{"$defs":{"Order":{"type":"object","title":"Order","properties":{"id":{"type":"integer","minimum":0,"maximum":9223372036854775807,"title":"Id"},` +
		`"tags":{"type":"array","items":{"type":"integer"},"uniqueItems":true,"title":"Tags"},"ref_id":{"type":"integer","minimum":0,"maximum":9223372036854775807}},"required":["id"]}},` +
		`"type":"object","properties":{"order":{"oneOf":[{"$ref":"#/$defs/Order"},{"type":"null"}]},"labels":{"type":"array","items":{"oneOf":[{"type":"string"},{"$ref":"#/$defs/Order"}]}},` +
		`"plain":{"type":["object","null"],"properties":{"id":{"type":"integer","minimum":0,"maximum":9223372036854775807,"title":"Id"},` +
		`"tags":{"type":"array","items":{"type":"integer"},"uniqueItems":true,"title":"Tags"},"ref_id":{"type":"integer","minimum":0,"maximum":9223372036854775807}}}}}`
	zodNullable = `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"order":{"anyOf":[{"type":"object","title":"Order",` +
		`"properties":{"id":{"type":"integer","minimum":0,"maximum":9223372036854775807,"title":"Id"},"tags":{"type":"array","items":{"type":"integer"},"uniqueItems":true,"title":"Tags"},` +
		`"ref_id":{"type":"integer","minimum":0,"maximum":9223372036854775807}},"required":["id"],"additionalProperties":false},{"type":"null"}]}},"additionalProperties":false}`
)

// A member or an item is judged as written alone when every branch of an
// alternative above it that the value holding it can pass restricts it: at a
// member a branch whose type excludes object is left out, at an item one
// whose type excludes array, as at a number one whose type lists neither
// number nor integer. So 2^63-1 passes a maximum of 2^63-1, though its
// float64 is 2^63, and adjacent snowflake ids pass uniqueItems, though their
// float64s are equal, below Pydantic's Optional[Model], Union[str, Model] and
// dict[str, Optional[Model]], OpenAPI's oneOf of the model and null and a
// list of string or the model, and zod's nullable object, as below the model
// itself, a list of it or a type list of object and null; and an integer past
// 2^53 binds whole below Optional[set[int]], Optional[dict[str, int]], then
// beside an else typed null, and an integer list beside a number map, stepped
// into as a list. On every validation path. Mutants it catches: no branch
// left out at a member, or at an item, or the two kinds swapped (each is
// refused).
func TestInputValidationBelowAnObjectBranchStaysExact(t *testing.T) {
	const (
		big     = "9007199254740995"
		integer = `{"type":"integer","maximum":` + big + `}`
		max64   = "9223372036854775807"
		snow    = "1728930182930910001,1728930182930910002,1728930182930910003"
	)
	for _, c := range []struct{ name, schema, arguments, want string }{
		{"pydantic Optional[Model] id", pydanticOptional, `{"order":{"id":` + max64 + `}}`, ""},
		{"pydantic Optional[Model] ref_id", pydanticOptional, `{"order":{"id":1,"ref_id":` + max64 + `}}`, ""},
		{"pydantic Optional[Model] id near 2^63", pydanticOptional, `{"order":{"id":9223372036854775000}}`, ""},
		{"pydantic Optional[Model] tags", pydanticOptional, `{"order":{"id":1,"tags":[` + snow + `]}}`, ""},
		{"pydantic list[Model] id", pydanticOptional, `{"orders":[{"id":` + max64 + `}]}`, ""},
		{"pydantic list[Model] tags", pydanticOptional, `{"orders":[{"id":1,"tags":[` + snow + `]}]}`, ""},
		{"pydantic Model id", pydanticOptional, `{"main":{"id":` + max64 + `}}`, ""},
		{"pydantic Union[str, Model] id", pydanticOptional, `{"label":{"id":` + max64 + `}}`, ""},
		{"pydantic dict[str, Optional[Model]] id", pydanticOptional, `{"by_key":{"a":{"id":` + max64 + `}}}`, ""},
		{"openapi oneOf of the model and null id", openAPINullable, `{"order":{"id":` + max64 + `}}`, ""},
		{"openapi list of string or the model id", openAPINullable, `{"labels":["bug",{"id":` + max64 + `}]}`, ""},
		{"openapi list of string or the model tags", openAPINullable, `{"labels":[{"id":1,"tags":[` + snow + `]}]}`, ""},
		{"openapi type list of object and null id", openAPINullable, `{"plain":{"id":` + max64 + `}}`, ""},
		{"zod nullable object id", zodNullable, `{"order":{"id":` + max64 + `}}`, ""},
		{"zod nullable object tags", zodNullable, `{"order":{"id":1,"tags":[` + snow + `]}}`, ""},
		{"Optional[set[int]]", `{"type":"object","properties":{"ids":{"anyOf":[{"type":"array","items":{"type":"integer"},"uniqueItems":true},{"type":"null"}]}}}`,
			`{"ids":[9007199254740993,9007199254740992]}`, "ids=[9007199254740993 9007199254740992]"},
		{"Optional[dict[str, int]]", `{"type":"object","properties":{"o":{"anyOf":[{"type":"object","additionalProperties":` + integer + `},{"type":"null"}]}}}`,
			`{"o":{"a":` + big + `}}`, ""},
		{"then beside an else typed null", `{"type":"object","properties":{"o":{"if":{"type":"object"},"then":{"properties":{"id":` + integer + `}},"else":{"type":"null"}}}}`,
			`{"o":{"id":` + big + `}}`, ""},
		{"integer list beside a number map", `{"type":"object","properties":{"ids":{"anyOf":[{"type":"array","items":` + integer + `},` +
			`{"type":"object","additionalProperties":{"type":"number","maximum":` + big + `}}]}}}`, `{"ids":[` + big + `]}`, "ids=[" + big + "]"},
	} {
		want := "ratio=0 id=0 xs=[] ids=[]"
		if c.want != "" {
			want = "ratio=0 id=0 xs=[] " + c.want
		}
		for _, p := range validationPaths() {
			t.Run(c.name+"/"+p.name, func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", p.options...)
				srv.AddTools(unionTool(c.schema, p.onDemand))
				assert.Equal(t, want, bindCall(t, srv, c.arguments, p.task))
			})
		}
	}
}

// Below an object branch a number is still judged as its float64 when a
// branch the value holding it can pass leaves it unrestricted:
// 0.99999999999999999999, 1 as its float64, fails an exclusiveMaximum of 1
// typed number below Pydantic's Optional[Model], at each level of it, in a
// list of the model and in dict[str, Optional[Model]], and below a draft-07
// optional model that is its $ref alone, and 0.99999999999999999999 beside 1
// fails uniqueItems in a list of numbers there; 9007199254740995 fails a
// maximum of itself typed number, or untyped, in the object branch beside
// null, in a branch typed object or null beside an integer one, in a branch
// typed array or null beside string and an integer list, in the map branch
// beside an integer list, stepped into as a map, and in a field one variant
// of a discriminated union types integer and the other does not name. On
// every validation path.
// Mutants it catches: a branch left out whose type lists object or array
// beside null; a branch left out that cannot name the member (each runs).
func TestInputValidationBelowAnObjectBranchJudgedAsBound(t *testing.T) {
	const (
		one   = "0.99999999999999999999"
		big   = "9007199254740995"
		under = `"maximum":` + big
		model = `{"type":"object","properties":{"id":{"type":"integer"},"ratio":{"type":"number","exclusiveMinimum":0,"exclusiveMaximum":1},` +
			`"ws":{"type":"array","items":{"type":"number"},"uniqueItems":true},"next":%s}}`
	)
	optional := `{"$defs":{"M":` + fmt.Sprintf(model, `{"anyOf":[{"$ref":"#/$defs/M"},{"type":"null"}],"default":null}`) + `},"type":"object","properties":{` +
		`"order":{"anyOf":[{"$ref":"#/$defs/M"},{"type":"null"}]},"items":{"type":"array","items":{"$ref":"#/$defs/M"}},` +
		`"by_id":{"type":"object","additionalProperties":{"anyOf":[{"$ref":"#/$defs/M"},{"type":"null"}]}}}}`
	draft07 := `{"$schema":"http://json-schema.org/draft-07/schema#","definitions":{"M":` + fmt.Sprintf(model, `{"$ref":"#/definitions/M"}`) + `},` +
		`"type":"object","properties":{"order":{"$ref":"#/definitions/M"}}}`
	for _, c := range []struct{ name, schema, arguments, at string }{
		{"Optional[Model]", optional, `{"order":{"ratio":` + one + `}}`, "/order/ratio: exclusiveMaximum"},
		{"Optional[Model] in Optional[Model]", optional, `{"order":{"next":{"ratio":` + one + `}}}`, "/order/next/ratio: exclusiveMaximum"},
		{"Optional[Model] in a list", optional, `{"items":[{"next":{"ratio":` + one + `}}]}`, "/items/0/next/ratio: exclusiveMaximum"},
		{"dict[str, Optional[Model]]", optional, `{"by_id":{"a":{"ratio":` + one + `}}}`, "/by_id/a/ratio: exclusiveMaximum"},
		{"numbers in Optional[Model]", optional, `{"order":{"ws":[` + one + `,1]}}`, "/order/ws: items at"},
		{"draft-07 optional model", draft07, `{"order":{"next":{"ratio":` + one + `}}}`, "/order/next/ratio: exclusiveMaximum"},
		{"number in the object branch beside null", `{"type":"object","properties":{"o":{"anyOf":[{"type":"null"},` +
			`{"type":"object","properties":{"id":{"type":"number",` + under + `}}}]}}}`, `{"o":{"id":` + big + `}}`, "/o/id: maximum"},
		{"untyped in the object branch beside null", `{"type":"object","properties":{"o":{"anyOf":[{"type":"null"},` +
			`{"type":"object","properties":{"id":{` + under + `}}}]}}}`, `{"o":{"id":` + big + `}}`, "/o/id: maximum"},
		{"branch typed object or null beside an integer one", `{"type":"object","properties":{"o":{"properties":{"id":{` + under + `}},"anyOf":[` +
			`{"type":["object","null"],"properties":{"id":{}}},{"type":"object","properties":{"id":{"type":"integer"}}}]}}}`, `{"o":{"id":` + big + `}}`, "/o/id: maximum"},
		{"branch typed array or null beside string and an integer list", `{"type":"object","properties":{"v":{"items":{` + under + `},"anyOf":[{"type":"string"},` +
			`{"type":["array","null"],"items":{"type":"number"}},{"type":"array","items":{"type":"integer"}}]}}}`, `{"v":[` + big + `]}`, "/v/0: maximum"},
		{"map branch beside an integer list", `{"type":"object","properties":{"v":{"anyOf":[{"type":"array","items":{"type":"integer"}},` +
			`{"type":"object","additionalProperties":{"type":"number",` + under + `}}]}}}`, `{"v":{"k":` + big + `}}`, "/v/k: maximum"},
		{"field one variant names", `{"type":"object","properties":{"pet":{"oneOf":[` +
			`{"type":"object","properties":{"kind":{"const":"a"},"chip":{"type":"integer",` + under + `}},"required":["kind"]},` +
			`{"type":"object","properties":{"kind":{"const":"b"}},"required":["kind"]}]}}}`, `{"pet":{"kind":"a","chip":` + big + `}}`, "/pet/chip: maximum"},
	} {
		for _, p := range validationPaths() {
			t.Run(c.name+"/"+p.name, func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", p.options...)
				srv.AddTools(unionTool(c.schema, p.onDemand))
				got := bindCall(t, srv, c.arguments, p.task)
				assert.True(t, strings.HasPrefix(got, "refused: input schema validation failed: "), "%s ran or was refused for another reason: %s", c.arguments, got)
				assert.Contains(t, got, c.at)
			})
		}
	}
}

// step is one step down a validator tree: into the member called key, or,
// when item is not negative, into the item at that index.
type step struct {
	key  string
	item int
}

// restrictedToInteger reports whether the schema w walks restricts the value
// path leads to from the arguments to integer.
func (w *restrictionWalk) restrictedToInteger(path []step) bool {
	if w.facts.past {
		return false
	}
	f := w.facts.root
	for _, s := range path {
		e := edge{name: -1, item: s.item}
		if s.item < 0 && f != never {
			e = w.memberEdge(f, s.key)
		}
		f = w.move(f, e)
	}
	return w.holdsFor(f)
}

// restrictedToInteger is restrictionWalk.restrictedToInteger asked of a walk
// of its own, over facts gathered afresh.
func restrictedToInteger(compiled *jsonschema.Schema, path []step) bool {
	w := restrictionWalk{facts: gatherRestrictions(compiled)}
	return w.restrictedToInteger(path)
}

// One walk answers each path for itself, asked in either order: an integer
// member or item asked first leaves the next one, which the schema does not
// restrict, unrestricted, and each answer matches a walk of its own. On a
// loop of schemas through $ref and anyOf on one value, which admits {"x":1}
// by its other branch, a step from one to the other restricts nothing,
// whichever path is asked first, and a schema whose $ref is itself restricts
// by its other keywords. A key some schema names never shares an answer with
// one none names, nor with one a pattern matches, wherever that schema lies:
// through allOf, prefixItems or patternProperties, or beside a pattern
// elsewhere. A formula over a property and a pattern that match one key
// (one of them must hold) is never one over two branches (each must), in
// either order of their names; an alternative two members above a number
// stays one over its branches; a tuple's length is read through allOf and
// across every schema a value's formula holds, in either order of them. A
// union of a map and a list restricts a member by its object branch alone and
// an item by its array branch alone; an alternative whose every branch
// excludes object restricts no member and leaves a member its object types
// integer restricted. Mutants it catches: an answer kept by step count or
// position rather than by schema and step; one decided by the order the
// loop is entered in; a loop of one schema, or of two, not found (each
// recurses without end); interning that ignores all or one; a moved formula
// joined as one of its terms; the tuple read from a schema's own keywords,
// or from a formula's first term alone; gathering that skips allOf,
// prefixItems, the schemas of patternProperties, or every pattern but the
// first (each answers wrongly).
func TestRestrictionWalkAnswersEachPath(t *testing.T) {
	const loop = `{"$defs":{"d0":{"$ref":"#/$defs/d2"},"d2":{"properties":{"x":{"type":"integer"}},"anyOf":[{"$ref":"#/$defs/d0"},{"type":"object"}]}},` +
		`"properties":{"a":{"$ref":"#/$defs/d2"},"b":{"$ref":"#/$defs/d0"}}}`
	looped, err := compileSchema("t", "input", []byte(loop))
	require.NoError(t, err)
	require.NoError(t, looped.Validate(map[string]any{"a": map[string]any{"x": json.Number("1")}, "b": map[string]any{"x": json.Number("1")}}), "the loop admits a value")
	for _, tc := range []struct {
		schema string
		paths  [][]step
		want   []bool
	}{
		{`{"type":"object","properties":{"xs":{"type":"array","prefixItems":[{"type":"integer"},{"exclusiveMaximum":1},{"type":"integer"}],"items":{"type":"number"}}}}`,
			[][]step{{{key: "xs", item: -1}, {item: 0}}, {{key: "xs", item: -1}, {item: 1}}, {{key: "xs", item: -1}, {item: 2}}, {{key: "xs", item: -1}, {item: 3}}},
			[]bool{true, false, true, false}},
		{`{"type":"object","properties":{"id":{"type":"integer"},"ratio":{"exclusiveMaximum":1},"o":{"properties":{"id":{"type":"number"},"n":{"type":"integer"}}}}}`,
			[][]step{{{key: "id", item: -1}}, {{key: "ratio", item: -1}}, {{key: "o", item: -1}, {key: "id", item: -1}}, {{key: "o", item: -1}, {key: "n", item: -1}}},
			[]bool{true, false, false, true}},
		{`{"$defs":{"n":{"type":"object","properties":{"id":{"type":"integer"},"x":{"type":"number"},"a":{"$ref":"#/$defs/n"}}}},"$ref":"#/$defs/n"}`,
			[][]step{{{key: "a", item: -1}, {key: "id", item: -1}}, {{key: "a", item: -1}, {key: "x", item: -1}}, {{key: "a", item: -1}, {key: "a", item: -1}, {key: "id", item: -1}}},
			[]bool{true, false, true}},
		{loop, [][]step{{{key: "a", item: -1}, {key: "x", item: -1}}, {{key: "b", item: -1}, {key: "x", item: -1}}}, []bool{true, false}},
		{loop, [][]step{{{key: "b", item: -1}, {key: "x", item: -1}}, {{key: "a", item: -1}, {key: "x", item: -1}}}, []bool{false, true}},
		{`{"$defs":{"s":{"$ref":"#/$defs/s","properties":{"x":{"type":"integer"},"y":{"$ref":"#/$defs/s"}}}},"properties":{"a":{"$ref":"#/$defs/s"}}}`,
			[][]step{{{key: "a", item: -1}, {key: "x", item: -1}}, {{key: "a", item: -1}, {key: "y", item: -1}, {key: "x", item: -1}}, {{key: "a", item: -1}, {key: "z", item: -1}}},
			[]bool{true, true, false}},
		{`{"type":"object","allOf":[{"properties":{"id":{"type":"integer"}}}],"additionalProperties":{"exclusiveMaximum":1}}`,
			[][]step{{{key: "id", item: -1}}, {{key: "r", item: -1}}}, []bool{true, false}},
		{fmt.Sprintf(oneOrEach, "a", "b"), [][]step{{{key: "a", item: -1}, {key: "k", item: -1}}, {{key: "b", item: -1}, {key: "k", item: -1}}}, []bool{true, false}},
		{fmt.Sprintf(oneOrEach, "b", "a"), [][]step{{{key: "a", item: -1}, {key: "k", item: -1}}, {{key: "b", item: -1}, {key: "k", item: -1}}}, []bool{false, true}},
		{`{"type":"object","properties":{"a":{"anyOf":[{"properties":{"o":{"properties":{"k":{"type":"integer","minimum":5}}}}},{"properties":{"o":{"properties":{"k":{"exclusiveMaximum":1}}}}}]}}}`,
			[][]step{{{key: "a", item: -1}, {key: "o", item: -1}, {key: "k", item: -1}}}, []bool{false}},
		{`{"type":"object","properties":{"xs":{"type":"array","allOf":[{"prefixItems":[{},{"exclusiveMaximum":1}],"items":{"type":"integer"}}]}}}`,
			[][]step{{{key: "xs", item: -1}, {item: 1}}, {{key: "xs", item: -1}, {item: 2}}}, []bool{false, true}},
		{`{"type":"object","properties":{"xs":{"type":"array"}},"patternProperties":{"^x":` + tupleOfTwo + `}}`,
			[][]step{{{key: "xs", item: -1}, {item: 1}}, {{key: "xs", item: -1}, {item: 2}}}, []bool{false, true}},
		{`{"type":"object","properties":{"xs":` + tupleOfTwo + `},"patternProperties":{"^x":{"type":"array"}}}`,
			[][]step{{{key: "xs", item: -1}, {item: 1}}, {{key: "xs", item: -1}, {item: 2}}}, []bool{false, true}},
		{`{"type":"object","properties":{"cfg":{"patternProperties":{"^zz":{}}},"m":{"patternProperties":{"^i":{"type":"integer"}},"additionalProperties":{"exclusiveMaximum":1}}}}`,
			[][]step{{{key: "m", item: -1}, {key: "id", item: -1}}, {{key: "m", item: -1}, {key: "r", item: -1}}}, []bool{true, false}},
		{`{"type":"object","properties":{"t":{"type":"array","prefixItems":[{"properties":{"id":{"type":"integer"}},"additionalProperties":{"exclusiveMaximum":1}}]}}}`,
			[][]step{{{key: "t", item: -1}, {item: 0}, {key: "id", item: -1}}, {{key: "t", item: -1}, {item: 0}, {key: "r", item: -1}}}, []bool{true, false}},
		{`{"type":"object","patternProperties":{"^t":{"properties":{"id":{"type":"integer"}},"additionalProperties":{"exclusiveMaximum":1}}}}`,
			[][]step{{{key: "t", item: -1}, {key: "id", item: -1}}, {{key: "t", item: -1}, {key: "r", item: -1}}}, []bool{true, false}},
		{`{"type":"object","properties":{"v":{"anyOf":[{"type":"object","additionalProperties":{"type":"number"}},{"type":"array","items":{"type":"integer"}}]}}}`,
			[][]step{{{key: "v", item: -1}, {key: "k", item: -1}}, {{key: "v", item: -1}, {item: 0}}}, []bool{false, true}},
		{`{"type":"object","properties":{"v":{"oneOf":[{"type":"object","additionalProperties":{"type":"integer"}},{"type":"array","items":{"type":"number"}}]}}}`,
			[][]step{{{key: "v", item: -1}, {key: "k", item: -1}}, {{key: "v", item: -1}, {item: 0}}}, []bool{true, false}},
		{`{"type":"object","properties":{"v":{"anyOf":[{"type":"null"},{"type":"string"}],"additionalProperties":{"exclusiveMaximum":1}}}}`,
			[][]step{{{key: "v", item: -1}, {key: "k", item: -1}}}, []bool{false}},
		{`{"type":"object","properties":{"v":{"anyOf":[{"type":"null"},{"type":"string"}],"properties":{"k":{"type":"integer"}},` +
			`"additionalProperties":{"exclusiveMaximum":1}}}}`,
			[][]step{{{key: "v", item: -1}, {key: "k", item: -1}}, {{key: "v", item: -1}, {key: "r", item: -1}}}, []bool{true, false}},
	} {
		compiled, err := compileSchema("t", "input", []byte(tc.schema))
		require.NoError(t, err)
		forward, backward := restrictionWalk{facts: gatherRestrictions(compiled)}, restrictionWalk{facts: gatherRestrictions(compiled)}
		for i, path := range tc.paths {
			assert.Equal(t, tc.want[i], forward.restrictedToInteger(path), "%s along %v, one walk", tc.schema, path)
			assert.Equal(t, tc.want[i], restrictedToInteger(compiled, path), "%s along %v, a walk of its own", tc.schema, path)
		}
		for i, path := range slices.Backward(tc.paths) {
			assert.Equal(t, tc.want[i], backward.restrictedToInteger(path), "%s along %v, one walk asked backwards", tc.schema, path)
		}
	}
}

// oneOrEach names, by its two verbs, a member whose k a property and a
// pattern match, one of which must restrict it, and one whose k two
// branches name, each of which must.
const oneOrEach = `{"$defs":{"I":{"type":"integer","not":{"const":1}},"N":{"exclusiveMaximum":1}},"type":"object","properties":{` +
	`"%s":{"type":"object","properties":{"k":{"$ref":"#/$defs/I"}},"patternProperties":{"^k$":{"$ref":"#/$defs/N"}}},` +
	`"%s":{"type":"object","anyOf":[{"properties":{"k":{"$ref":"#/$defs/I"}}},{"properties":{"k":{"$ref":"#/$defs/N"}}}]}}}`

// tupleOfTwo is a tuple whose second item is below 1 and whose items past it
// are integers.
const tupleOfTwo = `{"prefixItems":[{},{"exclusiveMaximum":1}],"items":{"type":"integer"}}`

// costValue is {"a":{"a":...{"id":9007199254740995,...}}} with depth "a"
// keys, the innermost object holding n distinct members "k0":1e-400 and on,
// or, with items set, "xs":[1e-400 x n].
func costValue(depth, n int, items bool) string {
	var b strings.Builder
	for range depth {
		b.WriteString(`{"a":`)
	}
	b.WriteString(`{"id":9007199254740995,`)
	if items {
		b.WriteString(`"xs":[`)
	}
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		if !items {
			b.WriteString(`"k`)
			b.WriteString(strconv.Itoa(i))
			b.WriteString(`":`)
		}
		b.WriteString("1e-400")
	}
	if items {
		b.WriteByte(']')
	}
	b.WriteByte('}')
	for range depth {
		b.WriteByte('}')
	}
	return b.String()
}

// costSchema is a recursive object of width k, which types id integer, xs
// an array of numbers, and its other members numbers: one that mixes in k
// schemas by allOf, each naming a member of its own (mixins); one that must
// pass one of k branches, each with an additionalProperties of its own
// (branches); or k kinds of node, each holding in a any of the k kinds by
// anyOf, written out in each (kinds).
func costSchema(family string, k int) string {
	const members = `"id":{"type":"integer"},"xs":{"type":"array","items":{"type":"number"}}`
	parts := make([]string, k)
	switch family {
	case "mixins":
		for i := range parts {
			parts[i] = `{"properties":{"m` + strconv.Itoa(i) + `":{"type":"string"}}}`
		}
		return `{"$defs":{"n":{"type":"object","allOf":[` + strings.Join(parts, ",") + `],` +
			`"properties":{"a":{"$ref":"#/$defs/n"},` + members + `},"additionalProperties":{"type":"number"}}},"$ref":"#/$defs/n"}`
	case "branches":
		for i := range parts {
			parts[i] = `{"properties":{"a":{},"id":{},"xs":{}},"additionalProperties":{"type":"number","minimum":-` + strconv.Itoa(i) + `}}`
		}
		return `{"$defs":{"n":{"type":"object","anyOf":[` + strings.Join(parts, ",") + `],` +
			`"properties":{"a":{"$ref":"#/$defs/n"},` + members + `}}},"$ref":"#/$defs/n"}`
	}
	refs := make([]string, k)
	for i := range refs {
		refs[i] = `{"$ref":"#/$defs/k` + strconv.Itoa(i) + `"}`
	}
	for i := range parts {
		parts[i] = `"k` + strconv.Itoa(i) + `":{"type":"object","properties":{"a":{"anyOf":[` + strings.Join(refs, ",") + `]},` + members + `},` +
			`"additionalProperties":{"type":"number","minimum":-` + strconv.Itoa(i) + `}}`
	}
	return `{"$defs":{` + strings.Join(parts, ",") + `},"$ref":"#/$defs/k0"}`
}

// Deciding which numbers are restricted to integer costs the same however
// wide or deep the value: for 2,000 inexact numbers, members or items, under
// a recursive object that mixes in k schemas, one that must pass one of k
// branches, and k kinds of node each holding any of the k, k 1 and 32, at the
// top and 60 levels down, floatArguments allocates no more than 2 KiB over
// what it does under {} beyond what it does so for 250 numbers half as deep,
// at most twice what it does under {}, where it only copies what it changes,
// and 64 KiB more, once the schema's facts are gathered, and keeps the
// integer id beside them as written. MEASURED with runtime.MemStats, the least
// of three runs: under {} 165 KB for members and 34 KB for items at the top.
// Mutants it catches: formulas not interned (deeper costs more), a member
// step remembered by its key (each key costs), items past the tuples not
// grouped (each index costs), a bound too tight for these calls (the id
// judged as float64).
func TestInputValidationRestrictionCostIsFlat(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	const n = 2000
	compile := func(schema string) *cachedToolSchema {
		compiled, err := compileSchema("t", "input", []byte(schema))
		require.NoError(t, err)
		return &cachedToolSchema{compiled: compiled}
	}
	measure := func(compiled *cachedToolSchema, value string) (int64, any) {
		tree, err := jsonschema.UnmarshalJSON(strings.NewReader(value))
		require.NoError(t, err)
		least, out := uint64(math.MaxUint64), any(nil)
		for range 3 {
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			floats, inexact := floatArguments(compiled, tree)
			runtime.ReadMemStats(&after)
			require.True(t, inexact)
			least, out = min(least, after.TotalAlloc-before.TotalAlloc), floats
		}
		return int64(least), out
	}
	open := compile(`{}`)
	for _, items := range []bool{false, true} {
		for _, depth := range []int{0, 60} {
			value, small := costValue(depth, n, items), costValue(depth/2, n/8, items)
			base, _ := measure(open, value)
			smallBase, _ := measure(open, small)
			for _, family := range []string{"mixins", "branches", "kinds"} {
				for _, k := range []int{1, 32} {
					t.Run(fmt.Sprintf("%s/k=%d/depth=%d/items=%v", family, k, depth, items), func(t *testing.T) {
						compiled := compile(costSchema(family, k))
						got, out := measure(compiled, value)
						gotSmall, _ := measure(compiled, small)
						t.Logf("floatArguments bytes: %d, under {} %d; walk %d, on the smaller value %d", got, base, got-base, gotSmall-smallBase)
						assert.LessOrEqual(t, got-base, gotSmall-smallBase+2<<10, "the walk's own allocation grows with the value")
						assert.LessOrEqual(t, got, 2*base+64<<10)
						for range depth {
							out = out.(map[string]any)["a"]
						}
						assert.Equal(t, json.Number("9007199254740995"), out.(map[string]any)["id"], "the integer id")
					})
				}
			}
		}
	}
}

// mixedMembers returns a schema whose object types id an integer up to
// 9007199254740995 and o an object of k number members p0 and on, which m
// mixins by allOf type again each, and the members of a call's o, 1e-400
// each.
func mixedMembers(m, k int) (string, string) {
	members, numbers := make([]string, k), make([]string, k)
	for i := range members {
		members[i] = `"p` + strconv.Itoa(i) + `":{"type":"number"}`
		numbers[i] = `"p` + strconv.Itoa(i) + `":1e-400`
	}
	o := `"o":{"type":"object","properties":{` + strings.Join(members, ",") + `}}`
	mixins := make([]string, m)
	for i := range mixins {
		mixins[i] = `{"properties":{` + o + `}}`
	}
	return `{"type":"object","allOf":[` + strings.Join(mixins, ",") + `],"properties":{"id":{"type":"integer","maximum":9007199254740995},` + o + `}}`,
		`"o":{` + strings.Join(numbers, ",") + `}`
}

// branchesOfOneModel returns a schema whose object types id an integer up to
// 9007199254740995 and o by one of b branches, each a $ref naming a
// member of its own, to one model of k number members p0 and on, and the
// members of a call's o, 1e-400 each.
func branchesOfOneModel(b, k int) (string, string) {
	members, numbers := make([]string, k), make([]string, k)
	for i := range members {
		members[i] = `"p` + strconv.Itoa(i) + `":{"type":"number"}`
		numbers[i] = `"p` + strconv.Itoa(i) + `":1e-400`
	}
	branches := make([]string, b)
	for i := range branches {
		branches[i] = `{"$ref":"#/$defs/M","properties":{"x` + strconv.Itoa(i) + `":{}}}`
	}
	return `{"$defs":{"M":{"type":"object","properties":{` + strings.Join(members, ",") + `}}},"type":"object",` +
			`"properties":{"id":{"type":"integer","maximum":9007199254740995},"o":{"anyOf":[` + strings.Join(branches, ",") + `]}}}`,
		`"o":{` + strings.Join(numbers, ",") + `}`
}

// Past its budget the walk restricts nothing: under a schema whose o must
// pass one of 1,000 branches of one model of 1,000 number members, each
// member's step takes hundreds of units to work out, more than a call of
// 1,003 values may do (walkBudget, 8,108, beside its allowance, the facts'
// bound): the id 9007199254740995, typed integer, is judged as its float64
// too and fails a maximum of itself, on every validation path, the first
// call and those after it alike; 9007199254740994, its float64's value,
// runs. Mutant it catches: no bound on a call's walk.
func TestInputValidationRestrictionPastTheWalkBudget(t *testing.T) {
	schema, members := branchesOfOneModel(1000, 1000)
	for _, p := range racePaths(validationPaths()) {
		t.Run(p.name, func(t *testing.T) {
			srv := NewMCPServer("test", "1.0.0", p.options...)
			srv.AddTools(unionTool(schema, p.onDemand))
			for range 2 {
				got := bindCall(t, srv, `{"id":9007199254740995,`+members+`}`, p.task)
				assert.True(t, strings.HasPrefix(got, "refused: input schema validation failed: "), "ran or was refused for another reason: %s", got)
			}
			assert.Equal(t, "ratio=0 id=9007199254740994 xs=[] ids=[]", bindCall(t, srv, `{"id":9007199254740994,`+members+`}`, p.task))
		})
	}
}

// allocated returns the bytes fn allocates, the least of three runs.
func allocated(fn func()) int64 {
	least := uint64(math.MaxUint64)
	for range 3 {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	return int64(least)
}

// A walk stops at its budget (its allowance beside its values' set to
// none), and the bound is exact. Under the schema
// whose o 64 mixins type again, about 3 units a mixin a member, the walk
// stops within one member of its budget, and floatArguments allocates no
// more than 128 bytes a unit of the budget beyond what judging every number
// as its float64 too does. A walk spends the same units whatever order the
// members are met in, and a budget one unit short of what a call under 16
// mixins and 100 members spends is over it, one of exactly that is not.
// MEASURED with runtime.MemStats: floatArguments 429 KB against a ceiling of
// 648 KB, for a budget of 4,908 units and 10 KB judging every number as its
// float64, 83 bytes a unit. Under the schema whose o must pass one of 1,000
// branches of one model, a member's step alone takes about 2,000 units, and
// the walk is cut short inside it, within 16 units of its budget. Mutants it
// catches: a walk that goes on past its budget, or finishes the step it is
// in; a budget that lets units past it.
func TestRestrictionWalkStopsAtItsBudget(t *testing.T) {
	setUp := func(m, k int) (*cachedToolSchema, *restrictionFacts, any) {
		schema, members := mixedMembers(m, k)
		compiled, err := compileSchema("t", "input", []byte(schema))
		require.NoError(t, err)
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(`{"id":9007199254740995,` + members + `}`))
		require.NoError(t, err)
		entry := &cachedToolSchema{compiled: compiled}
		facts := entry.restrictions()
		facts.allowance = 0
		return entry, facts, value
	}
	schema, facts, value := setUp(64, 200)
	w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value))}
	w.floats(value, facts.root)
	require.True(t, w.over())
	assert.LessOrEqual(t, w.spent, w.budget+3*64+4, "the walk went on past its budget")
	if !raceEnabled {
		got := allocated(func() { floatArguments(schema, value) })
		rerun := allocated(func() {
			nothing := restrictionWalk{facts: pastFacts}
			nothing.floats(value, never)
		})
		t.Logf("floatArguments %d bytes, judging every number as its float64 %d, budget %d units, spent %d", got, rerun, w.budget, w.spent)
		assert.LessOrEqual(t, got, 2*rerun+128*int64(w.budget))
	}

	_, facts, value = setUp(16, 100)
	spent := make(map[int]int)
	for range underRace(20, 4) {
		w := restrictionWalk{facts: facts}
		w.floats(value, facts.root)
		spent[w.spent]++
	}
	require.Len(t, spent, 1, "the units spent depend on the order the members are met in: %v", spent)
	for units := range spent {
		short := restrictionWalk{facts: facts, budget: units - 1}
		short.floats(value, facts.root)
		assert.True(t, short.over(), "%d units under a budget of %d", units, units-1)
		exact := restrictionWalk{facts: facts, budget: units}
		exact.floats(value, facts.root)
		assert.False(t, exact.over(), "%d units under a budget of %d", units, units)
	}

	oneModel, oneModelMembers := branchesOfOneModel(1000, 200)
	compiled, err := compileSchema("t", "input", []byte(oneModel))
	require.NoError(t, err)
	value, err = jsonschema.UnmarshalJSON(strings.NewReader(`{"id":9007199254740995,` + oneModelMembers + `}`))
	require.NoError(t, err)
	facts = (&cachedToolSchema{compiled: compiled}).restrictions()
	w = restrictionWalk{facts: facts, budget: walkBudget(countValues(value))}
	w.floats(value, facts.root)
	require.True(t, w.over())
	t.Logf("one step of 1,000 branches: %d units of %d", w.spent, w.budget)
	assert.LessOrEqual(t, w.spent, w.budget+16, "a step went on past the walk's budget")
}

// The first calls that need a schema's facts at once gather them once: 16
// calls on a fresh entry, released together, each get the same facts.
// Mutant it catches: gathering with no lock on the entry (each call gathers
// and keeps its own).
func TestRestrictionFactsGatheredOnce(t *testing.T) {
	schema, _ := unionMembers(50, 30, 80)
	compiled, err := compileSchema("t", "input", []byte(schema))
	require.NoError(t, err)
	for range 4 {
		entry := &cachedToolSchema{compiled: compiled}
		start := make(chan struct{})
		got := make([]*restrictionFacts, 16)
		var wg sync.WaitGroup
		for i := range got {
			wg.Go(func() {
				<-start
				got[i] = entry.restrictions()
			})
		}
		close(start)
		wg.Wait()
		for _, facts := range got {
			assert.Same(t, got[0], facts)
		}
	}
}

// openAPIPets is an OpenAPI pet store: a Pet that extends NewPet by allOf
// and types its id an int64 up to the int64 maximum, kinds kinds that extend
// Pet with fields of their own, every object open to vendor extensions, and
// a list of pets of oneOf the kinds; the call holds one pet of each kind, the
// first pet's id the int64 maximum.
func openAPIPets(kinds int) (string, string) {
	const ext = `,"patternProperties":{"^x-":{}}`
	defs := []string{
		`"NewPet":{"type":"object","properties":{"name":{"type":"string"},"tag":{"type":"string"},"weight_kg":{"type":"number","minimum":0},"born_ns":{"type":"integer"}},"required":["name"]` + ext + `}`,
		`"Pet":{"allOf":[{"$ref":"#/$defs/NewPet"},{"type":"object","properties":{"id":{"type":"integer","minimum":0,"maximum":9223372036854775807},"owner_id":{"type":"integer"}},"required":["id"]` + ext + `}]}`,
	}
	refs, pets := make([]string, kinds), make([]string, kinds)
	for i := range kinds {
		k := strconv.Itoa(i)
		defs = append(defs, `"Kind`+k+`":{"allOf":[{"$ref":"#/$defs/Pet"},{"type":"object","properties":{"species":{"const":"s`+k+`"},"k`+k+`_score":{"type":"number"},"k`+k+`_chip":{"type":"integer"}},"required":["species"]`+ext+`}]}`)
		refs[i] = `{"$ref":"#/$defs/Kind` + k + `"}`
		id := strconv.FormatInt(1728930182930910000+int64(i), 10)
		if i == 0 {
			id = "9223372036854775807"
		}
		pets[i] = `{"species":"s` + k + `","name":"n` + k + `","weight_kg":4.2000000000000001776,"born_ns":1733700000123456789,"id":` + id +
			`,"owner_id":9007199254740995,"k` + k + `_score":0.30000000000000004441,"k` + k + `_chip":982000001234561000,"x-source":"import"}`
	}
	return `{"$defs":{` + strings.Join(defs, ",") + `},"type":"object","properties":{"pets":{"type":"array","items":{"oneOf":[` + strings.Join(refs, ",") + `]}}}}`,
		`{"pets":[` + strings.Join(pets, ",") + `]}`
}

// unionEvents is a list of a discriminated union of b models by oneOf, each
// typing a shared id an integer up to the int64 maximum and 15 integer
// fields of its own; the call holds one event of each model, its fields
// nanosecond stamps and its id the int64 maximum.
func unionEvents(b int) (string, string) {
	defs, refs, events := make([]string, b), make([]string, b), make([]string, b)
	for i := range b {
		k := strconv.Itoa(i)
		props := []string{`"kind":{"const":"k` + k + `"}`, `"id":{"type":"integer","maximum":9223372036854775807}`}
		fields := []string{`"kind":"k` + k + `"`, `"id":9223372036854775807`}
		for j := range 15 {
			name := `"e` + k + `_` + strconv.Itoa(j) + `"`
			props = append(props, name+`:{"type":"integer"}`)
			fields = append(fields, name+`:1733700000123456789`)
		}
		defs[i] = `"E` + k + `":{"type":"object","properties":{` + strings.Join(props, ",") + `},"required":["kind"]}`
		refs[i] = `{"$ref":"#/$defs/E` + k + `"}`
		events[i] = `{` + strings.Join(fields, ",") + `}`
	}
	return `{"$defs":{` + strings.Join(defs, ",") + `},"type":"object","properties":{"events":{"type":"array","items":{"oneOf":[` + strings.Join(refs, ",") + `]}}}}`,
		`{"events":[` + strings.Join(events, ",") + `]}`
}

// pydanticOrders is what Pydantic writes for orders of line items: models
// in $defs, Optional members as anyOf with null, a recursive parent, maps of
// numbers; the call holds orders orders of items line items, each with a
// parent, its integers nanosecond stamps and 19-digit ids, its decimals
// written to 20 digits.
func pydanticOrders(orders, items int) (string, string) {
	const schema = `{"$defs":{` +
		`"Address":{"type":"object","properties":{"street":{"type":"string"},"lat":{"type":"number"},"lon":{"type":"number"},"geohash":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null}},"required":["street","lat","lon"]},` +
		`"Money":{"type":"object","properties":{"amount":{"type":"number"},"currency":{"type":"string"},"minor":{"anyOf":[{"type":"integer"},{"type":"null"}],"default":null}},"required":["amount","currency"]},` +
		`"LineItem":{"type":"object","properties":{"sku":{"type":"string"},"qty":{"type":"integer"},"unit_price":{"$ref":"#/$defs/Money"},"discount":{"anyOf":[{"$ref":"#/$defs/Money"},{"type":"null"}],"default":null},` +
		`"ts_ns":{"type":"integer"},"batch_id":{"anyOf":[{"type":"integer"},{"type":"null"}],"default":null},"attrs":{"type":"object","additionalProperties":{"anyOf":[{"type":"string"},{"type":"number"}]}}},"required":["sku","qty","unit_price","ts_ns"]},` +
		`"Order":{"type":"object","properties":{"id":{"type":"integer"},"created_ns":{"type":"integer"},"customer_id":{"type":"integer"},"shipping":{"$ref":"#/$defs/Address"},"billing":{"anyOf":[{"$ref":"#/$defs/Address"},{"type":"null"}],"default":null},` +
		`"items":{"type":"array","items":{"$ref":"#/$defs/LineItem"}},"totals":{"type":"object","additionalProperties":{"type":"number"}},"parent":{"anyOf":[{"$ref":"#/$defs/Order"},{"type":"null"}],"default":null}},"required":["id","created_ns","customer_id","shipping","items"]}` +
		`},"type":"object","properties":{"orders":{"type":"array","items":{"$ref":"#/$defs/Order"}},"cursor":{"anyOf":[{"type":"integer"},{"type":"null"}],"default":null},"request_id":{"type":"integer"}},"required":["orders","request_id"]}`
	const address = `{"street":"1 Main St","lat":48.14816000000000000213,"lon":17.10674000000000000991,"geohash":"u2s1"}`
	money := func(i int) string {
		return `{"amount":19.99000000000000021316` + strconv.Itoa(i%10) + `,"currency":"EUR","minor":1733700000123456789}`
	}
	order := func(o int, parent string) string {
		lines := make([]string, items)
		for i := range lines {
			lines[i] = `{"sku":"s` + strconv.Itoa(i) + `","qty":3,"unit_price":` + money(i) + `,"discount":` + money(i+1) + `,"ts_ns":1733700000123456789,"batch_id":` +
				strconv.FormatInt(7203685477581000+int64(i), 10) + `000,"attrs":{"w":0.10000000000000000555,"c":"red","h":12.5}}`
		}
		return `{"id":` + strconv.FormatInt(9223372036854710000+int64(o), 10) + `,"created_ns":1733700000123456789,"customer_id":9007199254740995,"shipping":` + address + `,"billing":` + address +
			`,"items":[` + strings.Join(lines, ",") + `],"totals":{"net":199.90000000000000568,"tax":39.980000000000003979}` + parent + `}`
	}
	list := make([]string, orders)
	for o := range list {
		list[o] = order(o, `,"parent":`+order(o+1000, ""))
	}
	return schema, `{"orders":[` + strings.Join(list, ",") + `],"cursor":1733700000123456789,"request_id":9007199254740995}`
}

// maxInt64 is the int64 maximum as JSON writes it; its float64 is 2^63.
const maxInt64 = "9223372036854775807"

// each joins what part returns for 0 to n-1 with commas.
func each(n int, part func(i string) string) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = part(strconv.Itoa(i))
	}
	return strings.Join(parts, ",")
}

// telemetryUnion is an event of one of b kinds by oneOf, each with an inline
// meta of an id, an int64 up to its maximum, and k-1 integer stamps; the
// call is an event of the first kind, its id at that maximum beside n-1
// nanosecond stamps.
func telemetryUnion(b, k, n int) (string, string) {
	defs := each(b, func(i string) string {
		return `"E` + i + `":{"type":"object","properties":{"kind":{"const":"k` + i + `"},"meta":{"type":"object","properties":{` +
			`"id":{"type":"integer","minimum":0,"maximum":` + maxInt64 + `},` + each(k-1, func(j string) string { return `"t` + j + `_ns":{"type":"integer"}` }) +
			`}}},"required":["kind"]}`
	})
	refs := each(b, func(i string) string { return `{"$ref":"#/$defs/E` + i + `"}` })
	return `{"$defs":{` + defs + `},"type":"object","properties":{"event":{"oneOf":[` + refs + `]}}}`,
		`{"event":{"kind":"k0","meta":{"id":` + maxInt64 + `,` + each(n-1, func(j string) string { return `"t` + j + `_ns":1733700000123456789` }) + `}}}`
}

// integerBranches is an object that must pass one of b branches, each typing
// the items of xs, or the keys that match ^q, an int64 of its own lower bound
// up to its maximum; the call holds one such number at that maximum.
func integerBranches(b int, pattern bool) (string, string) {
	branches := each(b, func(i string) string {
		integer := `{"type":"integer","minimum":-` + i + `,"maximum":` + maxInt64 + `}`
		if pattern {
			return `{"patternProperties":{"^q":` + integer + `}}`
		}
		return `{"properties":{"xs":{"items":` + integer + `}}}`
	})
	if pattern {
		return `{"type":"object","anyOf":[` + branches + `]}`, `{"q":` + maxInt64 + `}`
	}
	return `{"type":"object","anyOf":[` + branches + `]}`, `{"xs":[` + maxInt64 + `]}`
}

// namesAndPatterns is one object of n named members, id an int64 up to its
// maximum, and p patterns for vendor keys; the call holds the id at that
// maximum.
func namesAndPatterns(n, p int) (string, string) {
	return `{"type":"object","properties":{"id":{"type":"integer","maximum":` + maxInt64 + `},` +
			each(n-1, func(i string) string { return `"n` + i + `":{"type":"string"}` }) + `},"patternProperties":{` +
			each(p, func(i string) string { return `"^v` + i + `-":{"type":"string"}` }) + `}}`,
		`{"id":` + maxInt64 + `}`
}

// unionMembers is an object of p members, each one of the same m models by
// anyOf, every model naming an id, an int64 up to its maximum, and k integer
// fields of its own; the call holds the first member of the first model, its
// id at that maximum.
func unionMembers(p, m, k int) (string, string) {
	defs := each(m, func(i string) string {
		return `"M` + i + `":{"type":"object","properties":{"kind":{"const":"m` + i + `"},"id":{"type":"integer","maximum":` + maxInt64 + `},` +
			each(k, func(j string) string { return `"m` + i + `_` + j + `":{"type":"integer"}` }) + `},"required":["kind"]}`
	})
	refs := each(m, func(i string) string { return `{"$ref":"#/$defs/M` + i + `"}` })
	members := each(p, func(i string) string { return `"f` + i + `":{"anyOf":[` + refs + `],"title":"F` + i + `"}` })
	return `{"$defs":{` + defs + `},"type":"object","properties":{` + members + `}}`, `{"f0":{"kind":"m0","id":` + maxInt64 + `}}`
}

// mixinsBeside is an object that must pass m mixins, each naming a member of
// its own, beside id, an int64 up to its maximum, and k number members; the
// call holds the id at that maximum and each number 1e-400.
func mixinsBeside(m, k int) (string, string) {
	mixins := each(m, func(i string) string { return `{"properties":{"m` + i + `":{}}}` })
	return `{"type":"object","allOf":[` + mixins + `],"properties":{"id":{"type":"integer","maximum":` + maxInt64 + `},` +
			each(k, func(i string) string { return `"p` + i + `":{"type":"number"}` }) + `}}`,
		`{"id":` + maxInt64 + `,` + each(k, func(i string) string { return `"p` + i + `":1e-400` }) + `}`
}

// Ordinary schemas are restricted exactly, their walks well within budget:
// an OpenAPI pet store of 50 kinds, one pet of each, the first pet's id the
// int64 maximum its schema allows; discriminated unions of 30, 50 and 100
// models, one event of each, the shared id the int64 maximum; Pydantic
// orders, 20 of 20 line items; a telemetry event of one of 40 kinds whose
// meta holds 60 fields, its id the int64 maximum beside 54 nanosecond
// stamps, and of 100 kinds of 30 fields; an object of 3,000 branches, each
// typing an item, or a key a pattern matches, an int64 of its own lower
// bound, its one number the int64 maximum; one of 300 names and 300
// patterns; and one of 200 members each a union of the same 50 models of 40
// fields, or 50 of 30 models of 80; and one that must pass 1,000 mixins,
// each naming a member of its own, beside an int64 id and 200 numbers, each
// 1e-400 (mixinIndex). A call's units of work, MEASURED (units spent of
// the budget), are in the log. The pet store, the unions of 30 and the
// telemetry event of 40 kinds run on every validation path, their ids bound
// whole, and every int64 maximum stays as written. Mutants it catches: a
// budget with no allowance per value, or no allowance for the call's steps
// beside it; an allowance too low for a schema this size (each is over).
// Under the race detector the row of 200 members is left out and the paths
// are two (racePaths).
func TestInputValidationRestrictionRunsOrdinarySchemasExactly(t *testing.T) {
	type ordinary struct {
		name, schema, call string
		paths              bool
	}
	shape := func(name string, paths bool) func(schema, call string) ordinary {
		return func(schema, call string) ordinary { return ordinary{name, schema, call, paths} }
	}
	pets, petCall := openAPIPets(50)
	union30, union30Call := unionEvents(30)
	union50, union50Call := unionEvents(50)
	union100, union100Call := unionEvents(100)
	orders, ordersCall := pydanticOrders(20, 20)
	for _, c := range []ordinary{
		{"pet store of 50 kinds", pets, petCall, true},
		{"union of 30", union30, union30Call, true},
		{"union of 50", union50, union50Call, false},
		{"union of 100", union100, union100Call, false},
		{"Pydantic orders", orders, ordersCall, false},
		shape("telemetry of 40 kinds of 60 fields", true)(telemetryUnion(40, 60, 55)),
		shape("telemetry of 100 kinds of 30 fields", false)(telemetryUnion(100, 30, 22)),
		shape("3,000 branches typing an item", false)(integerBranches(3000, false)),
		shape("3,000 branches typing a pattern", false)(integerBranches(3000, true)),
		shape("300 names and 300 patterns", false)(namesAndPatterns(300, 300)),
		shape("200 members of 50 models of 40 fields", false)(unionMembers(200, 50, 40)),
		shape("50 members of 30 models of 80 fields", false)(unionMembers(50, 30, 80)),
		shape("1,000 mixins beside 200 numbers", false)(mixinsBeside(1000, 200)),
	} {
		if raceEnabled && c.name == "200 members of 50 models of 40 fields" {
			continue // dear under the race detector; 50 members of 30 models stands for its shape
		}
		t.Run(c.name, func(t *testing.T) {
			compiled, err := compileSchema("t", "input", []byte(c.schema))
			require.NoError(t, err)
			value, err := jsonschema.UnmarshalJSON(strings.NewReader(c.call))
			require.NoError(t, err)
			entry := &cachedToolSchema{compiled: compiled}
			facts := entry.restrictions()
			require.False(t, facts.past)
			for call := range 2 {
				w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
				w.floats(value, facts.root)
				t.Logf("call %d: %d units of %d", call, w.spent, w.budget)
				assert.False(t, w.over())
			}
			floats, _ := floatArguments(entry, value)
			out, err := json.Marshal(floats)
			require.NoError(t, err)
			if strings.Contains(c.call, maxInt64) {
				assert.Contains(t, string(out), maxInt64)
			}
			if strings.Contains(c.call, `"request_id":9007199254740995`) {
				assert.Contains(t, string(out), `"request_id":9007199254740995`)
			}
			if !c.paths {
				return
			}
			for _, p := range racePaths(validationPaths()) {
				srv := NewMCPServer("test", "1.0.0", p.options...)
				srv.AddTools(unionTool(c.schema, p.onDemand))
				assert.Equal(t, "ratio=0 id=0 xs=[] ids=[]", bindCall(t, srv, c.call, p.task), p.name)
			}
		})
	}
}

// patternChain returns a line of d models, each extending the next by allOf
// and typing the keys of a pattern of its own, below a root whose id is an
// integer up to 9007199254740995.
func patternChain(d int) string {
	defs := make([]string, d)
	for i := range defs {
		next := ""
		if i+1 < d {
			next = `,"allOf":[{"$ref":"#/$defs/D` + strconv.Itoa(i+1) + `"}]`
		}
		defs[i] = `"D` + strconv.Itoa(i) + `":{"type":"object","patternProperties":{"^c` + strconv.Itoa(i) + `_":{"type":"string"}}` + next + `}`
	}
	return `{"$defs":{` + strings.Join(defs, ",") + `},"type":"object",` +
		`"properties":{"id":{"type":"integer","maximum":9007199254740995}},"allOf":[{"$ref":"#/$defs/D0"}]}`
}

// A schema whose facts take more gathering than their bound restricts
// nothing: under a line of 1,000 models, each extending the next by allOf
// and typing a pattern of its own, every model holds the patterns of all
// below it, 500,000 in all, so gathering stops at its bound, allocating less
// than compiling the schema did, and the root's id 9007199254740995, typed
// integer, is judged as its float64 too and fails a maximum of itself. A
// line of 250 or of 400 models is within the bound, its id bound whole.
// MEASURED: see the log. Mutants it catches: gathering with no bound (it
// allocates more than compiling did); a bound with no base (250 is past it)
// or with nothing per reference to a schema (400 is).
func TestInputValidationRestrictionFactsPastTheirBound(t *testing.T) {
	schema := patternChain(1000)
	var compiled *jsonschema.Schema
	compiling := allocated(func() {
		var err error
		compiled, err = compileSchema("t", "input", []byte(schema))
		require.NoError(t, err)
	})
	var facts *restrictionFacts
	gathering := allocated(func() { facts = gatherRestrictions(compiled) })
	assert.True(t, facts.past)
	if !raceEnabled {
		t.Logf("gathering %d bytes, compiling %d", gathering, compiling)
		assert.Less(t, gathering, compiling)
	}
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
	srv.AddTools(unionTool(schema, false))
	got := bindCall(t, srv, `{"id":9007199254740995}`, false)
	assert.True(t, strings.HasPrefix(got, "refused: input schema validation failed: /id: maximum"), got)
	for _, d := range []int{250, 400} {
		srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
		srv.AddTools(unionTool(patternChain(d), false))
		assert.Equal(t, "ratio=0 id=9007199254740995 xs=[] ids=[]", bindCall(t, srv, `{"id":9007199254740995}`, false), "a line of %d", d)
	}
}

// The facts gathered of a schema hold every schema the walk reads below it,
// by $ref, properties, patternProperties, additionalProperties, prefixItems,
// items, a draft-07 tuple and its additionalItems, allOf, anyOf, oneOf, then
// and else, every name their properties hold and every pattern. Mutants it
// catches: gathering that skips any of these, or keeps one pattern alone.
func TestRestrictionFactsHoldEverySchema(t *testing.T) {
	for _, schema := range []string{
		`{"$defs":{"r":{"properties":{"viaRef":{}}}},"type":"object","$ref":"#/$defs/r",` +
			`"properties":{"p":{"properties":{"viaProperties":{}}},"xs":{"prefixItems":[{"properties":{"viaPrefixItems":{}}}],"items":{"properties":{"viaItems":{}}}}},` +
			`"patternProperties":{"^q":{"properties":{"viaPattern":{}}},"^z":{}},"additionalProperties":{"properties":{"viaAdditional":{}}},` +
			`"allOf":[{"properties":{"viaAllOf":{}}}],"anyOf":[{"properties":{"viaAnyOf":{}}}],"oneOf":[{"properties":{"viaOneOf":{}}}],` +
			`"if":{},"then":{"properties":{"viaThen":{}}},"else":{"properties":{"viaElse":{}}}}`,
		`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{` +
			`"t":{"items":[{"properties":{"viaTuple":{}}}],"additionalItems":{"properties":{"viaAdditionalItems":{}}}},"l":{"items":{"properties":{"viaList":{}}}}}}`,
	} {
		compiled, err := compileSchema("t", "input", []byte(schema))
		require.NoError(t, err)
		facts := gatherRestrictions(compiled)
		patterns := make(map[string]bool)
		for _, p := range facts.patterns {
			patterns[p.String()] = true
		}
		seen := make(map[*jsonschema.Schema]bool)
		var visit func(*jsonschema.Schema)
		visit = func(s *jsonschema.Schema) {
			if s == nil || seen[s] {
				return
			}
			seen[s] = true
			_, held := facts.index[s]
			assert.True(t, held, "%s: a schema at %s", schema, s.Location)
			visit(s.Ref)
			if refOnly(s) {
				return
			}
			for name, sub := range s.Properties {
				_, held := facts.names[name]
				assert.True(t, held, "%s: the name %s", schema, name)
				visit(sub)
			}
			for pattern, sub := range s.PatternProperties {
				assert.True(t, patterns[pattern.String()], "%s: the pattern %s", schema, pattern)
				visit(sub)
			}
			if sub, ok := s.AdditionalProperties.(*jsonschema.Schema); ok {
				visit(sub)
			}
			switch items := s.Items.(type) {
			case *jsonschema.Schema:
				visit(items)
			case []*jsonschema.Schema:
				for _, sub := range items {
					visit(sub)
				}
			}
			if sub, ok := s.AdditionalItems.(*jsonschema.Schema); ok {
				visit(sub)
			}
			for _, list := range [][]*jsonschema.Schema{s.PrefixItems, s.AllOf, s.AnyOf, s.OneOf, {s.Items2020, s.Then, s.Else}} {
				for _, sub := range list {
					visit(sub)
				}
			}
		}
		visit(compiled)
	}
}

// Before draft 2019-09 a schema with $ref is its $ref alone: the validator
// reads no keyword beside it, and the walk reads none either. Under a $ref
// to a number below 1, a type, allOf, anyOf, oneOf or then and else, plain
// or by $ref, that type the value integer, properties, patternProperties,
// additionalProperties, allOf, anyOf or then and else that type a member
// integer, and items, a tuple with additionalItems, allOf or then and else
// that type an item integer restrict nothing, in drafts 04, 06 and 07 and in
// a draft-07 resource inside a draft 2020-12 schema: 0.99999999999999999999,
// 1 as its float64, is refused, on every validation path. Mutant it catches:
// then and else read beside $ref (the draft-07 then and else legs run).
func TestInputValidationOldDraftRefIsItsRefAlone(t *testing.T) {
	const one = "0.99999999999999999999"
	const integer = `{"type":"integer"}`
	type leg struct{ name, schema, arguments string }
	var legs []leg
	for _, d := range []struct{ name, url, below1 string }{
		{"draft-07", "http://json-schema.org/draft-07/schema#", `"exclusiveMaximum":1`},
		{"draft-06", "http://json-schema.org/draft-06/schema#", `"exclusiveMaximum":1`},
		{"draft-04", "http://json-schema.org/draft-04/schema#", `"maximum":1,"exclusiveMaximum":true`},
	} {
		head := `{"$schema":"` + d.url + `","definitions":{"n":{"type":"number",` + d.below1 + `},` +
			`"o":{"type":"object","properties":{"ratio":{"type":"number",` + d.below1 + `}}},` +
			`"xs":{"type":"array","items":{"type":"number",` + d.below1 + `}},"i":` + integer + `},`
		for _, k := range []struct{ name, beside string }{
			{"type", `"type":"integer"`},
			{"allOf", `"allOf":[` + integer + `]`},
			{"anyOf", `"anyOf":[` + integer + `]`},
			{"oneOf", `"oneOf":[` + integer + `]`},
			{"then and else", `"if":{"minimum":0},"then":` + integer + `,"else":` + integer},
			{"then and else by $ref", `"if":{"minimum":0},"then":{"$ref":"#/definitions/i"},"else":{"$ref":"#/definitions/i"}`},
		} {
			legs = append(legs, leg{d.name + "/value beside " + k.name,
				head + `"type":"object","properties":{"ratio":{"$ref":"#/definitions/n",` + k.beside + `}}}`, `{"ratio":` + one + `}`})
		}
		member := `{"properties":{"ratio":` + integer + `}}`
		for _, k := range []struct{ name, beside string }{
			{"properties", `"properties":{"ratio":` + integer + `}`},
			{"patternProperties", `"patternProperties":{"^r":` + integer + `}`},
			{"additionalProperties", `"additionalProperties":` + integer},
			{"allOf", `"allOf":[` + member + `]`},
			{"anyOf", `"anyOf":[` + member + `]`},
			{"then and else", `"if":{"required":["ratio"]},"then":` + member + `,"else":` + member},
		} {
			legs = append(legs, leg{d.name + "/member beside " + k.name, head + `"$ref":"#/definitions/o",` + k.beside + `}`, `{"ratio":` + one + `}`})
		}
		item := `{"items":` + integer + `}`
		for _, k := range []struct{ name, beside string }{
			{"items", `"items":` + integer},
			{"tuple", `"items":[` + integer + `],"additionalItems":` + integer},
			{"allOf", `"allOf":[` + item + `]`},
			{"then and else", `"if":{"minItems":1},"then":` + item + `,"else":` + item},
		} {
			legs = append(legs, leg{d.name + "/item beside " + k.name,
				head + `"type":"object","properties":{"xs":{"$ref":"#/definitions/xs",` + k.beside + `}}}`, `{"xs":[` + one + `]}`})
		}
	}
	legs = append(legs, leg{"draft-07 resource in draft 2020-12", `{"type":"object","properties":{"ratio":{"$id":"https://example.com/old",` +
		`"$schema":"http://json-schema.org/draft-07/schema#","definitions":{"n":{"type":"number","exclusiveMaximum":1}},` +
		`"$ref":"#/definitions/n","if":{"minimum":0},"then":{"type":"integer"},"else":{"type":"integer"}}}}`, `{"ratio":` + one + `}`})
	for _, l := range legs {
		for _, p := range validationPaths() {
			t.Run(l.name+"/"+p.name, func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", p.options...)
				srv.AddTools(unionTool(l.schema, p.onDemand))
				got := bindCall(t, srv, l.arguments, p.task)
				assert.True(t, strings.HasPrefix(got, "refused: input schema validation failed: "), "%s ran or was refused for another reason: %s", l.arguments, got)
			})
		}
	}
}

// A number past a float64's range, 1e400, is refused at the call's decode as
// invalid params, before validation, at once and on demand: it never reaches
// a handler as +Inf.
func TestInputValidationNumberPastFloatRange(t *testing.T) {
	for _, onDemand := range []bool{false, true} {
		for _, task := range []bool{false, true} {
			t.Run(fmt.Sprintf("onDemand=%v/task=%v", onDemand, task), func(t *testing.T) {
				srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithTaskCapabilities(true, true, true), WithInputSchemaValidation())
				srv.AddTools(ratioTool(ratioSchema(`"number"`), onDemand))
				out, err := callForAnswer(t.Context(), srv, `{"ratio":1e400}`, task)
				require.NoError(t, err)
				var answer struct {
					Error *struct {
						Code int `json:"code"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal([]byte(out), &answer), out)
				require.NotNil(t, answer.Error, out)
				assert.Equal(t, mcp.INVALID_PARAMS, answer.Error.Code, out)
			})
		}
	}
}

// An integer stays exact past 2^53: under a schema that types it as integer,
// 9007199254740993 is refused by a maximum of 2^53, and 9007199254740995
// passes a maximum of itself and binds whole into an int64. Under one that
// types it as number it is judged as written too, since an integer field
// binds it whole: 9007199254740993 is refused, though its float64 is 2^53.
// As a number it is judged as its float64 9007199254740996 as well, which a
// float64 field binds, and is refused by a maximum of 9007199254740995.
// Mutants it catches: an integer judged as the float64 it rounds to
// (9007199254740995 refused); a number judged as its float64 alone, not also
// as written (9007199254740993 passes as 2^53 and binds whole).
func TestInputValidationIntegerStaysExact(t *testing.T) {
	const refused = "refused: input schema validation failed: /count: maximum"
	legs := []struct {
		typ, maximum, count, want string
	}{
		{`"integer"`, "9007199254740992", "9007199254740993", refused},
		{`"integer"`, "9007199254740995", "9007199254740995", "9007199254740995"},
		{`"number"`, "9007199254740992", "9007199254740993", refused},
		{`"number"`, "9007199254740995", "9007199254740995", refused},
	}
	for _, l := range legs {
		for _, onDemand := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/max=%s/count=%s/onDemand=%v", l.typ, l.maximum, l.count, onDemand), func(t *testing.T) {
				tool := mcp.NewToolWithRawSchema("t", "", json.RawMessage(`{"type":"object","properties":{"count":{"type":`+l.typ+`,"maximum":`+l.maximum+`}}}`))
				srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
				srv.AddTools(ServerTool{
					Tool: tool,
					Handler: mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a struct {
						Count int64 `json:"count"`
					}) (*mcp.CallToolResult, error) {
						return mcp.NewToolResultText(fmt.Sprint(a.Count)), nil
					}),
					ArgumentsOnDemand: onDemand,
				})
				assert.Contains(t, bindCall(t, srv, `{"count":`+l.count+`}`, false), l.want)
			})
		}
	}
}

// numberAsFloat tells a literal whose float64 holds its value from one whose
// float64 does not, however either is written; the test of a tree that holds
// only literals a float64 was encoded to allocates nothing.
func TestNumberAsFloat(t *testing.T) {
	for _, tc := range []struct {
		literal string
		exact   bool
	}{
		{"0", true}, {"-0", true}, {"0.000e5", true}, {"1", true}, {"-1.5", true}, {"100.50", true},
		{"0.1", true}, {"1e-7", true}, {"0.30000000000000004", true}, {"1e21", true}, {"123e-2", true},
		{"9007199254740992", true}, {"1.7976931348623157e308", true}, {"5e-324", true},
		{"1e-400", false}, {"0.99999999999999999999", false}, {"9007199254740993", false},
		{"0.1000000000000000000001", false}, {"-2.5e-324", false}, {"1e400", true},
	} {
		_, exact := numberAsFloat(tc.literal)
		assert.Equal(t, tc.exact, exact, tc.literal)
	}
	if raceEnabled {
		return
	}
	var tree any
	require.NoError(t, json.Unmarshal([]byte(`{"a":[0.1,1e-7,1e21,-1.5,{"b":0.30000000000000004}],"c":"1e-400"}`), &tree))
	encoded, err := json.Marshal(tree)
	require.NoError(t, err)
	numbers, err := normalizeRawArguments(encoded)
	require.NoError(t, err)
	assert.Zero(t, testing.AllocsPerRun(100, func() { holdsInexactNumber(numbers) }))
}

// lettersSchema is an object of a patternProperties typed number per letter
// of letters, each the unanchored letter, beside an allOf of mixins mixins of
// members number members x<m>y<k>, the first also typing id an integer up to
// the int64 maximum.
func lettersSchema(letters string, mixins, members int) string {
	patterns := make([]string, len(letters))
	for i := range letters {
		patterns[i] = `"` + letters[i:i+1] + `":{"type":"number"}`
	}
	all := make([]string, mixins)
	for m := range all {
		props := make([]string, members)
		for k := range props {
			props[k] = `"x` + strconv.Itoa(m) + `y` + strconv.Itoa(k) + `":{"type":"number"}`
		}
		if m == 0 {
			props = append([]string{`"id":{"type":"integer","maximum":` + maxInt64 + `}`}, props...)
		}
		all[m] = `{"type":"object","properties":{` + strings.Join(props, ",") + `}}`
	}
	return `{"type":"object","patternProperties":{` + strings.Join(patterns, ",") + `},"allOf":[` + strings.Join(all, ",") + `]}`
}

// lettersKeys returns the arguments of n keys no schema of lettersSchema
// names, z<letters>z for the subsets of letters numbered first and on, each
// a number past float64's precision: one key per class of the patterns.
func lettersKeys(letters string, first, n int) string {
	members := make([]string, n)
	for i := range members {
		key := "z"
		for j := range len(letters) {
			if (first+i)&(1<<j) != 0 {
				key += letters[j : j+1]
			}
		}
		members[i] = `"` + key + `z":0.10000000000000000001`
	}
	return "{" + strings.Join(members, ",") + "}"
}

// Whether a call runs depends on the call and the schema alone, not on the calls
// before it: under an object of 14 patterns beside 64 mixins of 100 members,
// the first typing id an integer up to the int64 maximum, a call holding
// that maximum binds it whole on a fresh tool, after one call whose 16,384
// keys fall in every class of the patterns, and after 64 calls of 256 such
// keys, on every validation path; and beside 24 open objects s<i>, after 24
// calls each holding one of them with every name of the mixins, 6,400 keys
// some schema names. Mutants it catches: steps kept with the facts once
// worked out, so such calls spend their bound and a call after them works
// out its steps on the budget of its values alone (refused, its id judged as
// its float64 too). Under the race detector it takes the first path alone,
// with 4 calls of named keys and 8 of 256 classes: what it proves is
// sequential, and every path and size runs without the detector.
func TestInputValidationRestrictionAnswersDependOnTheCallAlone(t *testing.T) {
	const letters = "abcdefghijklmn"
	schema := lettersSchema(letters, 64, 100)
	victim := `{"id":` + maxInt64 + `}`
	want := "ratio=0 id=" + maxInt64 + " xs=[] ids=[]"
	sections := `{"type":"object","properties":{` + each(24, func(i string) string { return `"s` + i + `":{"type":"object"}` }) +
		`},"allOf":` + lettersSchema("", 64, 100)[strings.Index(lettersSchema("", 64, 100), `"allOf":`)+len(`"allOf":`):]
	names := make([]string, 0, 6400)
	for m := range 64 {
		for k := range 100 {
			names = append(names, `"x`+strconv.Itoa(m)+`y`+strconv.Itoa(k)+`":0.10000000000000000001`)
		}
	}
	paths := validationPaths()
	if raceEnabled {
		paths = paths[:1]
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			tool := func(schema string) *MCPServer {
				srv := NewMCPServer("test", "1.0.0", p.options...)
				srv.AddTools(unionTool(schema, p.onDemand))
				return srv
			}
			named := tool(sections)
			assert.Equal(t, want, bindCall(t, named, victim, p.task), "on a fresh tool of open objects")
			for s := range underRace(24, 4) {
				bindCall(t, named, `{"s`+strconv.Itoa(s)+`":{`+strings.Join(names, ",")+`}}`, p.task)
			}
			assert.Equal(t, want, bindCall(t, named, victim, p.task), "after 24 calls of named keys")
			server := func() *MCPServer { return tool(schema) }
			assert.Equal(t, want, bindCall(t, server(), victim, p.task), "on a fresh tool")
			one := server()
			bindCall(t, one, lettersKeys(letters, 0, 1<<len(letters)), p.task)
			assert.Equal(t, want, bindCall(t, one, victim, p.task), "after one call of every class")
			many := server()
			for c := range underRace(64, 8) {
				bindCall(t, many, lettersKeys(letters, 256*c, 256), p.task)
			}
			assert.Equal(t, want, bindCall(t, many, victim, p.task), "after 64 calls")
		})
	}
}

// trafficCall returns arguments drawn by rng: up to 40 members, each named
// by one of names, by z, letters of letters and z, or by a key nothing names,
// holding a number past float64's precision, a list of them, or, down to
// depth, an object drawn the same way.
func trafficCall(rng *rand.Rand, names []string, letters string, depth int) map[string]any {
	call := make(map[string]any)
	for range 1 + rng.IntN(40) {
		var key string
		switch rng.IntN(3) {
		case 0:
			key = names[rng.IntN(len(names))]
		case 1:
			key = "z"
			for j := range len(letters) {
				if rng.IntN(2) == 0 {
					key += letters[j : j+1]
				}
			}
			key += "z"
		default:
			key = "k" + strconv.Itoa(rng.IntN(1000))
		}
		switch rng.IntN(4) {
		case 0:
			if depth > 0 {
				call[key] = trafficCall(rng, names, letters, depth-1)
				continue
			}
			call[key] = json.Number("0.10000000000000000001")
		case 1:
			call[key] = []any{json.Number(maxInt64), json.Number("0.10000000000000000001")}
		case 2:
			call[key] = json.Number(maxInt64)
		default:
			call[key] = json.Number("0.10000000000000000001")
		}
	}
	return call
}

// The answer to a call is one before any other call and after 200 calls of
// arbitrary keys on the same tool: under an object of
// patterns beside mixins, the telemetry event of 40 kinds, 3,000 branches
// typing a pattern, and 300 names beside 300 patterns, each call's int64
// maximum kept whole. Mutant it catches: steps kept with the facts past the
// call that worked them out.
func TestInputValidationRestrictionAnswersSurviveTraffic(t *testing.T) {
	const letters = "abcdefghij"
	telemetry, telemetryCall := telemetryUnion(40, 60, 55)
	patterns, patternsCall := integerBranches(3000, true)
	names, namesCall := namesAndPatterns(300, 300)
	for i, c := range []struct{ name, schema, call string }{
		{"patterns beside mixins", lettersSchema(letters, 16, 20), `{"id":` + maxInt64 + `,"x3y4":0.10000000000000000001,"zabz":0.10000000000000000001}`},
		{"telemetry of 40 kinds", telemetry, telemetryCall},
		{"3,000 branches typing a pattern", patterns, patternsCall},
		{"300 names and 300 patterns", names, namesCall},
	} {
		t.Run(c.name, func(t *testing.T) {
			compiled, err := compileSchema("t", "input", []byte(c.schema))
			require.NoError(t, err)
			value, err := jsonschema.UnmarshalJSON(strings.NewReader(c.call))
			require.NoError(t, err)
			answer := func(entry *cachedToolSchema) string {
				floats, inexact := floatArguments(entry, value)
				out, err := json.Marshal(floats)
				require.NoError(t, err)
				return strconv.FormatBool(inexact) + " " + string(out)
			}
			entry := &cachedToolSchema{compiled: compiled}
			first := answer(entry)
			assert.Contains(t, first, maxInt64)
			rng := rand.New(rand.NewPCG(uint64(i), 7))
			names := append(slices.Clone(entry.restrictions().nameList), "q", "qq", "id")
			for range 200 {
				floatArguments(entry, trafficCall(rng, names, letters, 2))
			}
			assert.Equal(t, first, answer(entry), "after traffic")
		})
	}
}

// namedPatterns returns an object of p patternProperties ^q<i>_ beside k
// number members n<j> no pattern matches, and a call naming each member
// once, a number past float64's precision each.
func namedPatterns(p, k int) (string, string) {
	return `{"type":"object","patternProperties":{` + each(p, func(i string) string { return `"^q` + i + `_":{"type":"number"}` }) +
			`},"properties":{` + each(k, func(i string) string { return `"n` + i + `":{"type":"number"}` }) + `}}`,
		`{` + each(k, func(i string) string { return `"n` + i + `":0.10000000000000000001` }) + `}`
}

// A call's steps are not kept past it: under an object of 300 patterns
// beside 3,000 named members, and of 1,000 beside 5,000, one call naming
// every member leaves the facts holding no more than they did, and less
// than the compiled schema, and its patterns tried, a unit each, take it
// past its budget. MEASURED with runtime.MemStats (heap held after a
// collection): see the log. Mutants it catches: every (name, pattern)
// answer kept with the facts (17.8 MB and 112 MB held against 3.3 MB and
// 6.7 MB compiled); a pattern tried at no unit.
func TestRestrictionStepsHoldWhatTheirBoundCounts(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector's allocations")
	}
	heap := func() int64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	for _, pk := range [][2]int{{300, 3000}, {1000, 5000}} {
		schema, call := namedPatterns(pk[0], pk[1])
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(call))
		require.NoError(t, err)
		before := heap()
		compiled, err := compileSchema("t", "input", []byte(schema))
		require.NoError(t, err)
		entry := &cachedToolSchema{compiled: compiled}
		facts := entry.restrictions()
		gathered := heap() - before
		floatArguments(entry, value)
		held := heap() - before - gathered
		t.Logf("p %d k %d: compiled and gathered %d bytes, held after one call %d, allowance %d", pk[0], pk[1], gathered, held, facts.allowance)
		assert.Less(t, held, gathered)
		w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
		w.floats(value, facts.root)
		assert.True(t, w.over(), "%d units of %d: a pattern tried for a named key is not a unit", w.spent, w.budget)
		runtime.KeepAlive(entry)
	}
}

// Calls on one tool at once read its facts safely: 16 calls at a time, four
// rounds on a fresh tool each, each call naming its own members of an object
// of patterns beside 64 mixins, its int64 id and keys no schema names; each
// gets the answer it gets alone. Mutant it catches, under -race: a call that
// writes to the facts (a data race).
func TestRestrictionFactsReadByCallsAtOnce(t *testing.T) {
	const letters = "abcd"
	compiled, err := compileSchema("t", "input", []byte(lettersSchema(letters, 64, 20)))
	require.NoError(t, err)
	calls := make([]any, 16)
	want := make([]string, len(calls))
	answer := func(entry *cachedToolSchema, value any) string {
		floats, inexact := floatArguments(entry, value)
		out, err := json.Marshal(floats)
		require.NoError(t, err)
		return strconv.FormatBool(inexact) + " " + string(out)
	}
	for g := range calls {
		members := []string{`"id":` + maxInt64, `"zabz":0.10000000000000000001`}
		for k := range 20 {
			members = append(members, `"x`+strconv.Itoa(g*4+k%4)+`y`+strconv.Itoa(k)+`":0.10000000000000000001`)
		}
		calls[g], err = jsonschema.UnmarshalJSON(strings.NewReader("{" + strings.Join(members, ",") + "}"))
		require.NoError(t, err)
		want[g] = answer(&cachedToolSchema{compiled: compiled}, calls[g])
	}
	for range 4 {
		entry := &cachedToolSchema{compiled: compiled}
		got := make([]string, len(calls))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for g := range calls {
			wg.Go(func() {
				<-start
				got[g] = answer(entry, calls[g])
			})
		}
		close(start)
		wg.Wait()
		assert.Equal(t, want, got)
	}
}

// paddedTuple returns a schema whose a is a tuple of pads objects, each of
// an anyOf of two integer p (a formula a call builds each), then first, whose
// w must pass an anyOf of two integer w and, by the pattern ^w, N, an
// exclusiveMinimum of 0, then second, whose w must pass T, a number, and N;
// and a call of pads int64 maxima p, first's w the int64 maximum and
// second's 1e-400.
func paddedTuple(pads int) (string, string) {
	pad := `{"type":"object","anyOf":[{"properties":{"p":{"type":"integer","title":"a"}}},{"properties":{"p":{"type":"integer","title":"b"}}}]},`
	return `{"type":"object","properties":{"a":{"type":"array","prefixItems":[` + strings.Repeat(pad, pads) +
			`{"$ref":"#/$defs/first"},{"$ref":"#/$defs/second"}]}},"$defs":{"N":{"exclusiveMinimum":0},"T":{"type":"number"},` +
			`"first":{"type":"object","allOf":[{"anyOf":[{"properties":{"w":{"type":"integer"}}},{"properties":{"w":{"type":"integer","minimum":-5}}}]}],"patternProperties":{"^w":{"$ref":"#/$defs/N"}}},` +
			`"second":{"type":"object","properties":{"w":{"$ref":"#/$defs/T"}},"patternProperties":{"^w":{"$ref":"#/$defs/N"}}}}}`,
		`{"a":[` + strings.Repeat(`{"p":`+maxInt64+`},`, pads) + `{"w":` + maxInt64 + `},{"w":1e-400}]}`
}

// A call numbers the formulas it builds past the facts' atoms, by whose
// numbers formulas are interned: under paddedTuple of 0 to 9 pads, second's
// w, restricted by nothing, is judged as its float64 too, 0, which fails
// exclusiveMinimum, and the formulas the call built are numbered past every
// atom. Mutant it catches: a call's formulas numbered from zero, so at 4
// pads the one built for first's w, numbered 5, is taken for the atom of N
// and T numbered 5, and 1e-400 is judged as written alone (laxer).
func TestRestrictionCallFormulasNumberedApart(t *testing.T) {
	for pads := range 10 {
		schema, call := paddedTuple(pads)
		compiled, err := compileSchema("t", "input", []byte(schema))
		require.NoError(t, err)
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(call))
		require.NoError(t, err)
		facts := (&cachedToolSchema{compiled: compiled}).restrictions()
		w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
		floats, inexact := w.floats(value, facts.root)
		require.True(t, inexact, "%d pads", pads)
		items := floats.(map[string]any)["a"].([]any)
		assert.Equal(t, float64(0), items[len(items)-1].(map[string]any)["w"], "%d pads", pads)
		assert.Error(t, compiled.Validate(floats), "%d pads", pads)
		require.NotNil(t, w.steps)
		for _, f := range w.steps.interned {
			assert.Greater(t, f.id, facts.atoms)
		}
	}
}

// chain returns an object that must pass n0 of depth schemas n<i>, each
// typing x a number and applying n<i+1> by allOf, beside, when mixins is not
// zero, mixins mixins of 100 number members, the first also typing id an
// integer up to the int64 maximum.
func chain(depth, mixins int) string {
	all := []string{`{"$ref":"#/$defs/n0"}`}
	for m := range mixins {
		props := each(100, func(k string) string { return `"x` + strconv.Itoa(m) + `y` + k + `":{"type":"number"}` })
		if m == 0 {
			props = `"id":{"type":"integer","maximum":` + maxInt64 + `},` + props
		}
		all = append(all, `{"type":"object","properties":{`+props+`}}`)
	}
	defs := make([]string, depth)
	for i := range defs {
		next := ""
		if i+1 < depth {
			next = `,"allOf":[{"$ref":"#/$defs/n` + strconv.Itoa(i+1) + `"}]`
		}
		defs[i] = `"n` + strconv.Itoa(i) + `":{"properties":{"x":{"type":"number","title":"` + strconv.Itoa(i) + `"}}` + next + `}`
	}
	return `{"type":"object","allOf":[` + strings.Join(all, ",") + `],"$defs":{` + strings.Join(defs, ",") + `}}`
}

// One call has one answer, whatever order its members are met in: beside a
// chain of 1,200 schemas each typing x, whose step costs more than a call's
// allowance, and 64 mixins, the first typing id an int64, the call holding
// x and id's maximum gets one answer on 40 fresh tools (MEASURED: refused,
// the call past its bound, every number of it judged as its float64 too).
// Mutant it catches: work kept with the facts past a bound tested between
// steps, so the call's answer depends on which member came first. Under the
// race detector it takes 2 tools.
func TestInputValidationRestrictionOneAnswerPerCall(t *testing.T) {
	schema := chain(1200, 64)
	answers := make(map[string]int)
	for range underRace(40, 2) {
		srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
		srv.AddTools(unionTool(schema, false))
		answers[bindCall(t, srv, `{"x":0.10000000000000000001,"id":`+maxInt64+`}`, false)]++
	}
	t.Logf("answers: %v", answers)
	assert.Len(t, answers, 1)
}

// A call's work stops at its bound and nothing of it is kept: one call of
// one member on a chain of 4,000 schemas, whose step would take some
// 8,000,000 units, spends no more than its budget and a formula's terms past
// it, and leaves the facts holding what they held; one of 400 keys no schema
// names, each stepping through the whole chain, stops within a schema of
// its budget. MEASURED with runtime.MemStats: see the log. Mutants it
// catches: a step never cut short (85.8 MB held); a schema stepped into past
// the budget. Under the race detector the chains are of 1,500 schemas, whose
// step still takes some 1,100,000 units.
func TestRestrictionWalkStopsInsideAStep(t *testing.T) {
	length := underRace(4000, 1500)
	compiled, err := compileSchema("t", "input", []byte(chain(length, 0)))
	require.NoError(t, err)
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(`{"x":0.10000000000000000001}`))
	require.NoError(t, err)
	wide, err := jsonschema.UnmarshalJSON(strings.NewReader(`{` + each(400, func(i string) string {
		k, _ := strconv.Atoi(i)
		return `"x` + strconv.Itoa(k/100) + `y` + strconv.Itoa(k%100) + `":0.10000000000000000001`
	}) + `}`))
	require.NoError(t, err)
	beside, err := compileSchema("t", "input", []byte(chain(length, 4)))
	require.NoError(t, err)
	besideFacts := (&cachedToolSchema{compiled: beside}).restrictions()
	require.False(t, besideFacts.past)
	entry := &cachedToolSchema{compiled: compiled}
	facts := entry.restrictions()
	require.False(t, facts.past)
	w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
	w.floats(value, facts.root)
	t.Logf("%d units of %d", w.spent, w.budget)
	assert.True(t, w.over())
	assert.LessOrEqual(t, w.spent, w.budget+1024)
	w = restrictionWalk{facts: besideFacts, budget: walkBudget(countValues(wide)) + besideFacts.allowance}
	w.floats(wide, besideFacts.root)
	t.Logf("keys the chain does not name: %d units of %d", w.spent, w.budget)
	assert.True(t, w.over())
	assert.LessOrEqual(t, w.spent, w.budget+8)
	if raceEnabled {
		return
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	floatArguments(entry, value)
	runtime.GC()
	runtime.ReadMemStats(&after)
	held := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("held after the call %d bytes", held)
	assert.Less(t, held, int64(1<<20))
	runtime.KeepAlive(entry)
}

// A call's budget grows with its values: a list of 80,000 int64 maxima under
// items typed integer up to that maximum, more values than the allowance
// alone covers, keeps every one as written. Mutant it catches: no units per
// value (the list judged as float64s, past the maximum).
func TestRestrictionWalkBudgetGrowsWithValues(t *testing.T) {
	compiled, err := compileSchema("t", "input", []byte(`{"type":"object","properties":{"ids":{"type":"array","items":{"type":"integer","maximum":`+maxInt64+`}}}}`))
	require.NoError(t, err)
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(`{"ids":[` + strings.TrimSuffix(strings.Repeat(maxInt64+",", 80000), ",") + `]}`))
	require.NoError(t, err)
	entry := &cachedToolSchema{compiled: compiled}
	require.Greater(t, 80000, walkBaseBudget+entry.restrictions().allowance)
	floats, inexact := floatArguments(entry, value)
	assert.False(t, inexact)
	assert.Equal(t, json.Number(maxInt64), floats.(map[string]any)["ids"].([]any)[79999])
}

// anyOfMeta is an event of one of b kinds by anyOf, each with an inline meta
// of k integer members up to the int64 maximum; the call is an event of the
// first kind, n of meta's members at that maximum.
func anyOfMeta(b, k, n int) (string, string) {
	defs := each(b, func(i string) string {
		return `"E` + i + `":{"type":"object","properties":{"kind":{"const":"k` + i + `"},"meta":{"type":"object","properties":{` +
			each(k, func(j string) string { return `"f` + j + `":{"type":"integer","maximum":` + maxInt64 + `}` }) + `}}},"required":["kind"]}`
	})
	refs := each(b, func(i string) string { return `{"$ref":"#/$defs/E` + i + `"}` })
	return `{"$defs":{` + defs + `},"type":"object","properties":{"event":{"anyOf":[` + refs + `]}}}`,
		`{"event":{"kind":"k0","meta":{` + each(n, func(j string) string { return `"f` + j + `":` + maxInt64 }) + `}}}`
}

// A call through a union allocates little beside the steps it takes: under
// telemetryUnion of 40 kinds and anyOfMeta of 100, a call of one event
// keeps every int64 as written, and floatArguments allocates no more than
// the ceiling; so too with anyOfMeta's root recursive ("self" a $ref to
// it, or "parent" an anyOf of that $ref and null), and with its union in
// $defs named by two properties, where the root or the union is a schema
// more than one keyword leads to. MEASURED with runtime.MemStats: see the
// log (about 100 KB for telemetryUnion and anyOfMeta of 25 members, 205 KB
// for the rows of 50). Mutant it catches: every step of a union's terms kept
// for the call (about 420 KB and 850 KB).
func TestRestrictionWalkAllocatesLittleOnUnions(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	telemetry, telemetryCall := telemetryUnion(40, 60, 55)
	narrow, narrowCall := anyOfMeta(100, 25, 20)
	wide, wideCall := anyOfMeta(100, 50, 50)
	recursive := wide[:len(wide)-2] + `,"self":{"$ref":"#"}}}`
	optional := wide[:len(wide)-2] + `,"parent":{"anyOf":[{"$ref":"#"},{"type":"null"}]}}}`
	cut := strings.Index(wide, `},"type":"object","properties":{"event":`)
	union := wide[cut+len(`},"type":"object","properties":{"event":`) : len(wide)-2]
	twice := wide[:cut] + `,"U":` + union + `},"type":"object","properties":{"event":{"$ref":"#/$defs/U"},"alt":{"$ref":"#/$defs/U"}}}`
	for _, shape := range [][3]string{
		{"telemetryUnion(40,60,55)", telemetry, telemetryCall},
		{"anyOfMeta(100,25,20)", narrow, narrowCall},
		{"anyOfMeta(100,50,50)", wide, wideCall},
		{"anyOfMeta(100,50,50) recursive", recursive, wideCall},
		{"anyOfMeta(100,50,50) optional parent", optional, wideCall},
		{"anyOfMeta(100,50,50) union named twice", twice, wideCall},
	} {
		compiled, err := compileSchema("t", "input", []byte(shape[1]))
		require.NoError(t, err)
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(shape[2]))
		require.NoError(t, err)
		entry := &cachedToolSchema{compiled: compiled}
		entry.restrictions()
		var inexact bool
		got := allocated(func() { _, inexact = floatArguments(entry, value) })
		validated := allocated(func() { _ = validateTree(compiled, value) })
		t.Logf("%s: floatArguments %d bytes, validateTree %d", shape[0], got, validated)
		assert.False(t, inexact, shape[0])
		assert.LessOrEqual(t, got, int64(320<<10), shape[0])
	}
}

// diamond returns an object of fields members f<i>, each a $ref to A0, and
// depth schemas D<i>, each applying A<i+1> twice by allOf, A<i> a $ref to
// D<i>, the last typing id an integer up to the int64 maximum; and a call
// naming each field with its id at that maximum.
func diamond(depth, fields int) (string, string) {
	defs := make([]string, 0, 2*depth+2)
	for i := range depth {
		a := `{"$ref":"#/$defs/A` + strconv.Itoa(i+1) + `"}`
		defs = append(defs, `"D`+strconv.Itoa(i)+`":{"allOf":[`+a+`,`+a+`]}`)
	}
	defs = append(defs, `"D`+strconv.Itoa(depth)+`":{"type":"object","properties":{"id":{"type":"integer","maximum":`+maxInt64+`}}}`)
	for i := range depth + 1 {
		defs = append(defs, `"A`+strconv.Itoa(i)+`":{"$ref":"#/$defs/D`+strconv.Itoa(i)+`"}`)
	}
	return `{"type":"object","properties":{` + each(fields, func(i string) string { return `"f` + i + `":{"$ref":"#/$defs/A0"}` }) +
			`},"$defs":{` + strings.Join(defs, ",") + `}}`,
		`{` + each(fields, func(i string) string { return `"f` + i + `":{"id":` + maxInt64 + `}` }) + `}`
}

// A call keeps a step for a schema more than one keyword leads to, and for
// no other: under diamond of depth 20 and 50 fields, where each D<i+1> is
// reached twice from D<i> through the alias A<i+1>, a call naming every
// field spends a few units a level and keeps each id as written; along
// chain of 200, each schema reached by one keyword, a call of x keeps no
// step. Mutants it catches: no step kept (2^20 steps, past the budget); an
// alias's references not added to its target's (the same); every step kept.
func TestRestrictionStepsKeptForSharedSchemasOnly(t *testing.T) {
	walk := func(schema, call string) (*restrictionWalk, any, bool) {
		compiled, err := compileSchema("t", "input", []byte(schema))
		require.NoError(t, err)
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(call))
		require.NoError(t, err)
		facts := (&cachedToolSchema{compiled: compiled}).restrictions()
		require.False(t, facts.past)
		w := &restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
		floats, inexact := w.floats(value, facts.root)
		return w, floats, inexact
	}
	schema, call := diamond(20, 50)
	w, floats, inexact := walk(schema, call)
	t.Logf("diamond: %d units of %d", w.spent, w.budget)
	assert.False(t, w.over())
	assert.LessOrEqual(t, w.spent, 512)
	assert.False(t, inexact)
	assert.Equal(t, json.Number(maxInt64), floats.(map[string]any)["f49"].(map[string]any)["id"])
	w, _, _ = walk(chain(200, 0), `{"x":0.10000000000000000001}`)
	t.Logf("chain: %d units of %d", w.spent, w.budget)
	assert.False(t, w.over())
	require.NotNil(t, w.steps)
	assert.Empty(t, w.steps.down)
}

// Gathering counts the names a long allOf's members name: an allOf of 400
// $refs to one model of 400 members, 160,000 names to index against a bound
// of some 91,000 units, takes the facts past their bound. Mutant it catches:
// the index's names gathered at no unit.
func TestRestrictionFactsCountTheNamesOfMixins(t *testing.T) {
	schema := `{"type":"object","allOf":[` + each(400, func(string) string { return `{"$ref":"#/$defs/M"}` }) +
		`],"$defs":{"M":{"type":"object","properties":{` + each(400, func(i string) string { return `"m` + i + `":{"type":"integer"}` }) + `}}}}`
	compiled, err := compileSchema("t", "input", []byte(schema))
	require.NoError(t, err)
	assert.True(t, (&cachedToolSchema{compiled: compiled}).restrictions().past)
}

// A call is charged for each term of a union it steps through: under an
// event of one of 1,000 kinds by anyOf, each with an inline meta, the first
// kind's naming 1,000 members no other kind's names, a call of one event
// whose meta names every member steps through 1,000 metas a member, a unit
// each, past its budget, and stops within a few units of it. Mutants it
// catches: a term stepped through at no unit (the call within its budget);
// a term stepped through past the budget.
func TestRestrictionWalkChargesEachTermOfAUnion(t *testing.T) {
	kinds := each(1000, func(i string) string {
		members := `"k` + i + `":{"type":"string"}`
		if i == "0" {
			members = each(1000, func(j string) string { return `"m` + j + `":{"type":"number"}` })
		}
		return `{"type":"object","properties":{"meta":{"type":"object","properties":{` + members + `}}}}`
	})
	compiled, err := compileSchema("t", "input", []byte(`{"type":"object","properties":{"event":{"anyOf":[`+kinds+`]}}}`))
	require.NoError(t, err)
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(`{"event":{"meta":{` + each(1000, func(j string) string { return `"m` + j + `":0.10000000000000000001` }) + `}}}`))
	require.NoError(t, err)
	facts := (&cachedToolSchema{compiled: compiled}).restrictions()
	require.False(t, facts.past)
	w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
	w.floats(value, facts.root)
	t.Logf("%d units of %d", w.spent, w.budget)
	assert.True(t, w.over())
	assert.LessOrEqual(t, w.spent, w.budget+8)
}

// derivedUnion returns an event of one of k kinds by oneOf, each kind an
// allOf of a shared base and a part of its own refining the base's cfg, cfg
// in the base an anyOf of u objects of n integer members up to the int64
// maximum, each of its own lower bound; and a call of one event whose cfg
// holds every member at that maximum.
func derivedUnion(k, n, u int) (string, string) {
	cfg := `{"anyOf":[` + each(u, func(i string) string {
		return `{"type":"object","properties":{` + each(n, func(j string) string {
			return `"f` + j + `":{"type":"integer","minimum":-` + i + `,"maximum":` + maxInt64 + `}`
		}) + `}}`
	}) + `]}`
	kinds := each(k, func(j string) string {
		return `"D` + j + `":{"allOf":[{"$ref":"#/$defs/base"},{"properties":{"kind":{"const":"k` + j + `"},"cfg":{"type":"object"}}}]}`
	})
	return `{"$defs":{"base":{"type":"object","properties":{"cfg":` + cfg + `}},` + kinds + `},"type":"object","properties":{"event":{"oneOf":[` +
			each(k, func(j string) string { return `{"$ref":"#/$defs/D` + j + `"}` }) + `]}}}`,
		`{"event":{"kind":"k0","cfg":{` + each(n, func(j string) string { return `"f` + j + `":` + maxInt64 }) + `}}}`
}

// A step a union's kinds share is worked out once a call: under
// derivedUnion of 60 kinds, 50 members and a cfg of 40 objects, every kind's
// step into cfg holds the base's, and a call of one event spends 12,507
// units, keeps every member as written and runs. Mutant it catches: a term
// whose schema applies others stepped anew for each formula holding it
// (254,410 units, past the budget, the call refused).
func TestRestrictionWalkStepsASharedTermOnce(t *testing.T) {
	schema, call := derivedUnion(60, 50, 40)
	compiled, err := compileSchema("t", "input", []byte(schema))
	require.NoError(t, err)
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(call))
	require.NoError(t, err)
	facts := (&cachedToolSchema{compiled: compiled}).restrictions()
	require.False(t, facts.past)
	w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
	floats, inexact := w.floats(value, facts.root)
	t.Logf("%d units of %d", w.spent, w.budget)
	assert.False(t, w.over())
	assert.Equal(t, 12507, w.spent)
	assert.False(t, inexact)
	assert.Equal(t, json.Number(maxInt64), floats.(map[string]any)["event"].(map[string]any)["cfg"].(map[string]any)["f49"])
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
	srv.AddTools(unionTool(schema, false))
	got := bindCall(t, srv, call, false)
	assert.False(t, strings.HasPrefix(got, "refused"), got)
}

// chainNaming returns depth schemas n<i> by allOf, each naming x an integer
// of its own lower bound up to the int64 maximum, and a call of x at that
// maximum.
func chainNaming(depth int) (string, string) {
	defs := each(depth, func(i string) string {
		n, _ := strconv.Atoi(i)
		next := ""
		if n+1 < depth {
			next = `,"allOf":[{"$ref":"#/$defs/n` + strconv.Itoa(n+1) + `"}]`
		}
		return `"n` + i + `":{"properties":{"x":{"type":"integer","minimum":-` + i + `,"maximum":` + maxInt64 + `}}` + next + `}`
	})
	return `{"type":"object","allOf":[{"$ref":"#/$defs/n0"}],"$defs":{` + defs + `}}`, `{"x":` + maxInt64 + `}`
}

// A chain of schemas each naming one key costs a call the square of its
// depth: each schema joins its own to the formula of those below it. At
// depth 400 a call of x spends 81,002 units and keeps x as written; at
// depth 500 it passes its budget and x is judged as its float64 too. This
// pins a known cost on purpose, until it is fixed: a change to the cost
// moves both.
func TestRestrictionChainNamingOneKeyCostsItsSquare(t *testing.T) {
	for _, c := range []struct {
		depth, units int
		over         bool
	}{{400, 81002, false}, {500, 0, true}} {
		schema, call := chainNaming(c.depth)
		compiled, err := compileSchema("t", "input", []byte(schema))
		require.NoError(t, err)
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(call))
		require.NoError(t, err)
		facts := (&cachedToolSchema{compiled: compiled}).restrictions()
		require.False(t, facts.past)
		w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
		w.floats(value, facts.root)
		t.Logf("depth %d: %d units of %d", c.depth, w.spent, w.budget)
		assert.Equal(t, c.over, w.over(), "depth %d", c.depth)
		if !c.over {
			assert.Equal(t, c.units, w.spent, "depth %d", c.depth)
		}
	}
}

// derivedKinds returns an event of one of k kinds by oneOf, each kind a
// shared base applied beside a part of its own naming cfg: by allOf, by a
// oneOf of the base alone, or by a $ref beside properties (draft 2020-12), as
// apply says; the base's cfg one object of n integer members up to the int64
// maximum beside p patterns matching none of them; and a call of one event
// whose cfg holds every member at that maximum.
func derivedKinds(k, n, p int, apply string) (string, string) {
	patterns := ""
	if p > 0 {
		patterns = `,"patternProperties":{` + each(p, func(i string) string { return `"^p` + i + `$":{}` }) + `}`
	}
	cfg := `{"type":"object","properties":{` + each(n, func(j string) string {
		return `"f` + j + `":{"type":"integer","maximum":` + maxInt64 + `}`
	}) + `}` + patterns + `}`
	kinds := each(k, func(j string) string {
		own := `"properties":{"kind":{"const":"k` + j + `"},"cfg":{"type":"object"}}`
		switch apply {
		case "oneOf":
			return `"D` + j + `":{"oneOf":[{"$ref":"#/$defs/base"}],` + own + `}`
		case "ref":
			return `"D` + j + `":{"$ref":"#/$defs/base",` + own + `}`
		}
		return `"D` + j + `":{"allOf":[{"$ref":"#/$defs/base"},{` + own + `}]}`
	})
	return `{"$schema":"https://json-schema.org/draft/2020-12/schema","$defs":{"base":{"type":"object","properties":{"cfg":` + cfg + `}},` + kinds + `},"type":"object","properties":{"event":{"oneOf":[` +
			each(k, func(j string) string { return `{"$ref":"#/$defs/D` + j + `"}` }) + `]}}}`,
		`{"event":{"kind":"k0","cfg":{` + each(n, func(j string) string { return `"f` + j + `":` + maxInt64 }) + `}}}`
}

// A term a union's kinds share through their base is stepped once a call:
// under derivedKinds of 100 kinds, base.cfg, one keyword leads to but below
// the base every kind applies, sits in each kind's formula; a call naming its
// 500 members spends 102,507 units, and one naming 100 members beside 10
// patterns 22,917, and both run with every member as written; so too with the
// base applied by a oneOf of it alone or by a $ref beside properties (102,407
// units each). Mutant it catches: a step from a term below the base charged
// again for each formula holding it (110,145 units, past the budget,
// refused).
func TestRestrictionWalkStepsABaseTermOnce(t *testing.T) {
	for _, c := range []struct {
		apply       string
		n, p, units int
	}{{"allOf", 500, 0, 102507}, {"allOf", 100, 10, 22917}, {"oneOf", 500, 0, 102407}, {"ref", 500, 0, 102407}} {
		schema, call := derivedKinds(100, c.n, c.p, c.apply)
		compiled, err := compileSchema("t", "input", []byte(schema))
		require.NoError(t, err)
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(call))
		require.NoError(t, err)
		facts := (&cachedToolSchema{compiled: compiled}).restrictions()
		require.False(t, facts.past)
		w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
		floats, inexact := w.floats(value, facts.root)
		t.Logf("%s n %d p %d: %d units of %d", c.apply, c.n, c.p, w.spent, w.budget)
		assert.Equal(t, c.units, w.spent, "%s n %d p %d", c.apply, c.n, c.p)
		assert.False(t, inexact, "n %d p %d", c.n, c.p)
		cfg := floats.(map[string]any)["event"].(map[string]any)["cfg"].(map[string]any)
		for j := range c.n {
			require.Equal(t, json.Number(maxInt64), cfg["f"+strconv.Itoa(j)], "n %d p %d f%d", c.n, c.p, j)
		}
		srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
		srv.AddTools(unionTool(schema, false))
		got := bindCall(t, srv, call, false)
		assert.False(t, strings.HasPrefix(got, "refused"), "n %d p %d: %s", c.n, c.p, got)
	}
}

// A list of an optional model, an anyOf of a $ref to a model of n integer
// members and null, spends the same units whichever branch comes first: the
// null branch is left out before it is stepped into, so it neither voids the
// alternative nor saves the model's steps. A call of m items, each holding
// every member at the int64 maximum, spends 46, 10,655 and 103,105 units for
// n 10, 200 and 1000 and m 1, 50 and 100, and keeps every member as written.
// Mutant it catches: a branch stepped into before its type is read (null
// first voids the alternative: 36, 10,455 and 102,105 units, every member
// judged as its float64 too).
func TestRestrictionWalkUnitsBelowAnOptionalModelIgnoreBranchOrder(t *testing.T) {
	for _, c := range []struct{ n, m, units int }{{10, 1, 46}, {200, 50, 10655}, {1000, 100, 103105}} {
		model := `{"type":"object","properties":{` + each(c.n, func(j string) string {
			return `"f` + j + `":{"type":"integer","maximum":` + maxInt64 + `}`
		}) + `}}`
		object := `{` + each(c.n, func(j string) string { return `"f` + j + `":` + maxInt64 }) + `}`
		call := `{"list":[` + each(c.m, func(string) string { return object }) + `]}`
		for _, branches := range []string{`{"$ref":"#/$defs/M"},{"type":"null"}`, `{"type":"null"},{"$ref":"#/$defs/M"}`} {
			schema := `{"$defs":{"M":` + model + `},"type":"object","properties":{"list":{"type":"array","items":{"anyOf":[` + branches + `]}}}}`
			compiled, err := compileSchema("t", "input", []byte(schema))
			require.NoError(t, err)
			value, err := jsonschema.UnmarshalJSON(strings.NewReader(call))
			require.NoError(t, err)
			facts := (&cachedToolSchema{compiled: compiled}).restrictions()
			require.False(t, facts.past)
			w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
			_, inexact := w.floats(value, facts.root)
			assert.Equal(t, c.units, w.spent, "n %d m %d, branches %s", c.n, c.m, branches)
			assert.False(t, inexact, "n %d m %d, branches %s", c.n, c.m, branches)
		}
	}
}

// keysBeside returns an object cfg of n members f<i>, each an object whose
// y is an integer up to the int64 maximum, beside the pattern "^f" whose
// schema M every member matches too, so each member's formula is one of its
// own holding M, which one keyword leads to: with mode pat M holds p patterns
// of its own matching no key; with any, ref and te it applies p branches
// each naming y: as an anyOf, by a $ref beside its type to an anyOf of them,
// or as an allOf under then beside an else. The call holds every f<i>.y at
// that maximum.
func keysBeside(n, p int, mode string) (string, string) {
	m := `{"type":"object","patternProperties":{` + each(p, func(j string) string { return `"^q` + j + `$":{}` }) + `}}`
	branches := each(p, func(j string) string { return `{"properties":{"y":{"minimum":-1` + j + `}}}` })
	defs := ""
	switch mode {
	case "any":
		m = `{"type":"object","anyOf":[` + branches + `]}`
	case "ref":
		m = `{"type":"object","$ref":"#/$defs/Big"}`
		defs = `"$defs":{"Big":{"anyOf":[` + branches + `]}},`
	case "te":
		m = `{"type":"object","if":{"required":["y"]},"then":{"allOf":[` + branches + `]},"else":{"properties":{"y":{"minimum":-7}}}}`
	}
	members := each(n, func(i string) string {
		return `"f` + i + `":{"type":"object","properties":{"y":{"type":"integer","maximum":` + maxInt64 + `}}}`
	})
	return `{` + defs + `"type":"object","properties":{"cfg":{"type":"object","properties":{` + members + `},"patternProperties":{"^f":` + m + `}}}}`,
		`{"cfg":{` + each(n, func(i string) string { return `"f` + i + `":{"y":` + maxInt64 + `}` }) + `}}`
}

// A step is charged once a call, and each time it is taken again it is
// uncharged, as a kept step's lookup was, and does no more than a unit's
// work; the assertion bounds that work per repeat, not the number of
// repeats: under keysBeside of 1000 members, M sits in each
// member's formula; a call spends 10,004 units with M plain, 110,105 with
// 100 patterns of its own, 12,605, 12,606 and 12,609 with 300 branches by
// anyOf, by a $ref beside its type, and under then, and each runs with every
// y as written; the plain M's step is taken again uncharged 999 times, with
// no unit's work counted, since M names no y and into answers at once.
// Mutants it catches: a step charged each time it is
// taken; a step from a schema with patterns of its own taken again
// uncharged (101 units' work each); one from a schema that applies others
// by anyOf, $ref or then and else so taken (more than a unit's work each).
func TestRestrictionWalkKeepsADearTermStep(t *testing.T) {
	for _, c := range []struct {
		mode     string
		p, units int
	}{{"pat", 0, 10004}, {"pat", 100, 110105}, {"any", 300, 12605}, {"ref", 300, 12606}, {"te", 300, 12609}} {
		schema, call := keysBeside(1000, c.p, c.mode)
		compiled, err := compileSchema("t", "input", []byte(schema))
		require.NoError(t, err)
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(call))
		require.NoError(t, err)
		facts := (&cachedToolSchema{compiled: compiled}).restrictions()
		require.False(t, facts.past)
		w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
		floats, inexact := w.floats(value, facts.root)
		t.Logf("%s %d: %d units of %d, %d taken again for %d units' work", c.mode, c.p, w.spent, w.budget, w.steps.again, w.steps.unpaid)
		assert.Equal(t, c.units, w.spent, "%s %d", c.mode, c.p)
		assert.LessOrEqual(t, w.steps.unpaid, w.steps.again, "%s %d", c.mode, c.p)
		if c.p == 0 {
			assert.Equal(t, 999, w.steps.again)
		}
		assert.False(t, inexact, c.mode)
		cfg := floats.(map[string]any)["cfg"].(map[string]any)
		for i := range 1000 {
			require.Equal(t, json.Number(maxInt64), cfg["f"+strconv.Itoa(i)].(map[string]any)["y"], "%s f%d", c.mode, i)
		}
		srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
		srv.AddTools(unionTool(schema, false))
		got := bindCall(t, srv, call, false)
		assert.False(t, strings.HasPrefix(got, "refused"), "%s: %s", c.mode, got)
	}
}

// floodSchema returns objs object models under the root, each naming fields
// integer fields of its own, with no $ref, pattern or additionalProperties,
// so a key one model names is a plain step under every other.
func floodSchema(objs, fields int) string {
	models := make([]string, objs)
	for i := range objs {
		own := make([]string, fields)
		for j := range fields {
			own[j] = fmt.Sprintf(`"f%dx%d":{"type":"integer"}`, i, j)
		}
		models[i] = fmt.Sprintf(`"o%d":{"type":"object","properties":{%s}}`, i, strings.Join(own, ","))
	}
	return `{"type":"object","properties":{` + strings.Join(models, ",") + `}}`
}

// A call cannot choose the steps it takes to crowd stepSet: under floodSchema
// of 100 models of 10 fields, a valid call naming under the models fields
// other models name, the 13,000 (model, field) pairs whose keys an unseeded
// multiplicative hash puts first, runs within its budget and stepSet looks at
// no more than 8 slots a key, its seed drawn anew each run. MEASURED: 5.6 to
// 6.2 slots a key and no key spilled over 300 runs (-count=300), so the bound
// holds with room for any seed but a rare one. Mutant it catches: the first
// slot from that hash, unseeded (about 11,000 slots a key).
func TestRestrictionStepsCannotBeCrowded(t *testing.T) {
	const objs, fields, n = 100, 10, 13000
	schema := floodSchema(objs, fields)
	compiled, err := compileSchema("t", "input", []byte(schema))
	require.NoError(t, err)
	facts := (&cachedToolSchema{compiled: compiled}).restrictions()
	require.False(t, facts.past)
	spent := 0
	steps := newRestrictionSteps(facts, &spent, 0)
	type pair struct {
		obj, name string
		hash      uint64
	}
	var pairs []pair
	for i := range objs {
		obj := "o" + strconv.Itoa(i)
		atom := facts.atomOf(compiled.Properties[obj])
		for name, id := range facts.names {
			key, ok := steps.plainStep(atom, edge{name: id, item: -1})
			require.True(t, ok)
			pairs = append(pairs, pair{obj, name, ^key * 0x9e3779b97f4a7c15})
		}
	}
	slices.SortFunc(pairs, func(a, b pair) int {
		if a.hash != b.hash {
			return cmp.Compare(a.hash, b.hash)
		}
		return strings.Compare(a.obj+"/"+a.name, b.obj+"/"+b.name)
	})
	by := map[string][]string{}
	for _, p := range pairs[:n] {
		by[p.obj] = append(by[p.obj], `"`+p.name+`":9007199254740993`)
	}
	members := make([]string, 0, len(by))
	for obj, fields := range by {
		members = append(members, `"`+obj+`":{`+strings.Join(fields, ",")+`}`)
	}
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(`{` + strings.Join(members, ",") + `}`))
	require.NoError(t, err)
	require.NoError(t, compiled.Validate(value))
	w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
	w.floats(value, facts.root)
	set := &w.steps.stepped
	t.Logf("%d keys, %d slots looked at (%.1f a key), %d spilled, %d units of %d", set.n, set.probes,
		float64(set.probes)/float64(set.n), len(set.spill), w.spent, w.budget)
	assert.False(t, w.over())
	assert.GreaterOrEqual(t, set.n, n)
	assert.LessOrEqual(t, set.probes, 8*set.n)
}

// stepSet answers as a set does whatever its seed: with the seed forced to
// zero, every key's first slot is one and every key past the first stepRun
// spills, and the set grows with keys spilled; with seeds forced to {0,1}
// and drawn at random, the keys spread. For keys shaped as plainStep's, edge
// keys among them (0, 2^32-1, 0xFFFFFFFE_FFFFFFFF), each added several times
// in a mixed order, add reports a key new exactly when a map does, n counts
// the keys, and each lies in the slots or in spill, never in both. Mutant it
// catches: spill not looked in before a key is added to it.
func TestRestrictionStepSetIsExact(t *testing.T) {
	for _, c := range []struct {
		name  string
		force bool
		seed  [2]uint64
		n     int
	}{
		{"one slot", true, [2]uint64{0, 0}, 2000},
		{"top bits", true, [2]uint64{0, 1}, 20000},
		{"random", false, [2]uint64{}, 20000},
	} {
		r := rand.New(rand.NewPCG(uint64(c.n), 77))
		keys := []uint64{0, 1, math.MaxUint32, 0xFFFFFFFE_FFFFFFFF, 0xFFFFFFFE_FFFFFFFE, 1 << 63, 1<<32 | 1<<31}
		for len(keys) < c.n {
			switch r.IntN(3) {
			case 0:
				keys = append(keys, uint64(r.IntN(4000))<<32|uint64(r.IntN(4000)))
			case 1:
				keys = append(keys, uint64(r.IntN(50))<<32|1<<31|uint64(r.IntN(1<<20)))
			default:
				keys = append(keys, r.Uint64()&^(1<<32))
			}
		}
		h := &stepSet{}
		if c.force {
			h.slots, h.shift, h.seed = make([]uint64, 64), 58, c.seed
		}
		ref := map[uint64]bool{}
		grewSpilled := 0
		for range 4 * c.n {
			k := keys[r.IntN(len(keys))]
			before, spilled := len(h.slots), len(h.spill)
			got := h.add(k)
			if len(h.slots) != before && spilled > 0 {
				grewSpilled++
			}
			require.Equal(t, !ref[k], got, "%s: key %#x", c.name, k)
			ref[k] = true
		}
		for k := range ref {
			require.False(t, h.add(k), "%s: key %#x again", c.name, k)
		}
		inSlots := 0
		for _, s := range h.slots {
			if s != 0 {
				inSlots++
				_, both := h.spill[s]
				require.False(t, both, "%s: %#x in the slots and in spill", c.name, ^s)
			}
		}
		t.Logf("%s: %d keys, %d in slots, %d spilled, grown %d times with keys spilled", c.name, h.n, inSlots, len(h.spill), grewSpilled)
		assert.Equal(t, len(ref), h.n, c.name)
		assert.Equal(t, h.n, inSlots+len(h.spill), c.name)
		if c.force && c.seed == [2]uint64{} {
			assert.Positive(t, grewSpilled, c.name)
		}
	}
}

// A failure of the second pass, the number judged as the float64 nearest it,
// names the number as sent and that float64 when the failing place holds it,
// or, for uniqueItems, the equal items that were judged so: in the default
// refusal and in the Message a handler reads, where the reason alone can read
// as got equal to want. A failure of an object or an array for any other
// keyword names none, whatever numbers it holds: the note never names a
// number that did not fail, nor one judged as written. The note comes whole,
// its literal cut at 64 bytes, or not at all: only in the room the whole
// pointer and the reason leave. The refusal is the same result otherwise,
// and a failure of the number as written reads as before. Mutants it
// catches: the note left out, a container's failure naming a number below
// it, a uniqueItems failure naming an item it does not, any inexact literal
// named, the literal written whole, the note written past the room left.
func TestInputValidationFloatPassNamesTheNumber(t *testing.T) {
	const failed = "input schema validation failed: "
	long := strings.Repeat("p", 440)
	nines := "0." + strings.Repeat("9", 1000)
	enumOf := func(n int) string {
		return `{"type":"object","properties":{"x":{"enum":[9007199254740993,"` + strings.Repeat("a", n) + `"]}}}`
	}
	legs := []struct {
		name, schema, arguments, line string
	}{
		{"maximum", `{"type":"object","properties":{"id":{"maximum":9223372036854775807}}}`, `{"id":9223372036854775807}`,
			"/id: maximum: got 9.223372036854776×10¹⁸, want 9.223372036854776×10¹⁸ (sent 9223372036854775807, judged as the float64 9223372036854776000)"},
		{"exclusiveMaximum", `{"type":"object","properties":{"x":{"type":"number","exclusiveMaximum":1}}}`, `{"x":0.99999999999999999999}`,
			"/x: exclusiveMaximum: got 1, want 1 (sent 0.99999999999999999999, judged as the float64 1)"},
		{"uniqueItems", `{"type":"object","properties":{"ids":{"uniqueItems":true}}}`, `{"ids":[9007199254740993,9007199254740992]}`,
			"/ids: items at 0 and 1 are equal (/ids/0 sent 9007199254740993, judged as the float64 9007199254740992)"},
		// The equal items are named, not an inexact number before them.
		{"uniqueItemsNamesTheEqualItems", `{"type":"object","properties":{"ids":{"uniqueItems":true}}}`, `{"ids":[1.00000000000000000001,5,9007199254740993,9007199254740992]}`,
			"/ids: items at 2 and 3 are equal (/ids/2 sent 9007199254740993, judged as the float64 9007199254740992)"},
		{"uniqueItemsBothJudged", `{"type":"object","properties":{"ids":{"uniqueItems":true}}}`, `{"ids":[9007199254740993,9007199254740992.6]}`,
			"/ids: items at 0 and 1 are equal (/ids/0 sent 9007199254740993, /ids/1 sent 9007199254740992.6, judged as the float64 9007199254740992)"},
		// A failure of a container for another keyword names no number:
		// here /x failed as its float64, and /a caused nothing.
		{"ifThen", `{"type":"object","if":{"properties":{"x":{"const":1}},"required":["x"]},"then":{"required":["y"]}}`, `{"a":0.10000000000000000001,"x":1.00000000000000000001}`,
			"<root>: missing property 'y'"},
		{"not", `{"type":"object","properties":{"o":{"not":{"properties":{"z":{"const":1}},"required":["z"]}}}}`, `{"o":{"z":1.00000000000000000001,"b":0.10000000000000000001,"a":0.5}}`,
			"/o: 'not' failed"},
		{"longLiteral", `{"type":"object","properties":{"x":{"type":"number","exclusiveMaximum":1}}}`, `{"x":` + nines + `}`,
			"/x: exclusiveMaximum: got 1, want 1 (sent " + nines[:64] + "..., judged as the float64 1)"},
		// A note that fits after the reason is written; one that does not
		// is left out whole, and a long pointer stays whole.
		{"noteFits", enumOf(380), `{"x":9007199254740993}`,
			"/x: value must be one of 9007199254740993, '" + strings.Repeat("a", 380) + "' (sent 9007199254740993, judged as the float64 9007199254740992)"},
		{"lineFull", enumOf(440), `{"x":9007199254740993}`,
			"/x: value must be one of 9007199254740993, '" + strings.Repeat("a", 440) + "'"},
		{"longPointer", `{"type":"object","properties":{"` + long + `":{"type":"number","exclusiveMaximum":1}}}`, `{"` + long + `":0.99999999999999999999}`,
			"/" + long + ": exclusiveMaximum: got 1, want 1"},
		// A line of the second pass at a number judged as written names
		// none: here /x took then's branch as its float64, and /y, typed
		// integer, failed as sent.
		{"integerOnThen", `{"type":"object","properties":{"x":{},"y":{"type":"integer"}},"if":{"properties":{"x":{"const":1}},"required":["x"]},"then":{"properties":{"y":{"maximum":0}}}}`, `{"x":1.00000000000000000001,"y":9007199254740993}`,
			"/y: maximum: got 9.007199254740992×10¹⁵, want 0"},
		// Refused as written: the text is the first pass's.
		{"asWritten", `{"type":"object","properties":{"id":{"maximum":9223372036854775807}}}`, `{"id":9223372036854775808}`,
			"/id: maximum: got 9.223372036854776×10¹⁸, want 9.223372036854776×10¹⁸"},
	}
	for _, leg := range legs {
		t.Run(leg.name, func(t *testing.T) {
			tool := ServerTool{Tool: mcp.NewToolWithRawSchema("t", "", json.RawMessage(leg.schema)), Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("ran"), nil
			}}
			srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
			srv.AddTools(tool)
			want, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
				"content": []any{map[string]any{"type": "text", "text": failed + leg.line}}, "isError": true,
			}})
			require.NoError(t, err)
			assert.JSONEq(t, string(want), hookCall(t, srv, leg.arguments, false))

			var seen []InputViolation
			srv = NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputValidationHandler(func(_ context.Context, _ mcp.Tool, _ CallArguments, f InputValidationFailure) (*mcp.CallToolResult, bool) {
				seen = f.Violations
				return nil, false
			}))
			srv.AddTools(tool)
			hookCall(t, srv, leg.arguments, false)
			require.Len(t, seen, 1)
			assert.Equal(t, leg.line, seen[0].Message)
		})
	}
}

// A failure of a number's type in the second pass carries no note: the
// float64 did not change the number's type, though the same number's other
// failure there names it. Mutant it catches: a type failure given the note.
func TestInputValidationFloatPassLeavesTypeUnnoted(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
	srv.AddTools(ServerTool{Tool: mcp.NewToolWithRawSchema("t", "", json.RawMessage(`{"type":"object","properties":{"x":{"oneOf":[{"type":"number","exclusiveMaximum":1},{"type":"string"}]}}}`)), Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ran"), nil
	}})
	text, isError := hookAnswer(t, hookCall(t, srv, `{"x":0.99999999999999999999}`, false))
	assert.True(t, isError, text)
	assert.Equal(t, "input schema validation failed: /x: exclusiveMaximum: got 1, want 1 (sent 0.99999999999999999999, judged as the float64 1); /x: got number, want string", text)
}

// Each place's note is worked out once, whatever keywords fail there, for
// the text and the handler's view alike, and a type failure there gets none.
// Mutant it catches: the note worked out per leaf.
func TestInputValidationFloatNoteOncePerPlace(t *testing.T) {
	inv := invalidCall(t, `{"type":"object","properties":{"x":{"oneOf":[{"allOf":[{"enum":[0.99999999999999999999]},{"exclusiveMaximum":1}]},{"type":"string"}]}}}`, `{"x":0.99999999999999999999}`)
	const note = " (sent 0.99999999999999999999, judged as the float64 1)"
	lines := strings.Split(strings.TrimPrefix(inv.Error(), failed), "; ")
	require.Len(t, lines, 3, inv.Error())
	noted := 0
	for _, line := range lines {
		if strings.HasSuffix(line, note) {
			noted++
		}
	}
	assert.Equal(t, 2, noted, inv.Error())
	assert.Contains(t, lines, "/x: got number, want string")
	failure := projectFailure(inv)
	require.Len(t, failure.Violations, 3)
	for _, v := range failure.Violations {
		assert.Equal(t, v.Keyword != "type", strings.HasSuffix(v.Message, note), v.Message)
	}
	assert.Len(t, inv.notes, 1, "the note of /x worked out once")
}

// A note takes nothing from the handler's list: a failure of the second pass
// lists the violations, sides and omissions a failure as written lists, its
// Messages each ending with the note. Mutant it catches: the note's bytes
// counted against a violation's or the list's budget, which leaves a
// violation or an expected value out.
func TestInputValidationFloatNoteLeavesTheListAsIs(t *testing.T) {
	const note = " (sent 9007199254740993, judged as the float64 9007199254740992)"
	failure := func(schema, args string) InputValidationFailure {
		var seen InputValidationFailure
		srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputValidationHandler(func(_ context.Context, _ mcp.Tool, _ CallArguments, f InputValidationFailure) (*mcp.CallToolResult, bool) {
			seen = f
			return nil, false
		}))
		srv.AddTools(ServerTool{Tool: mcp.NewToolWithRawSchema("t", "", json.RawMessage(schema)), Handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ran"), nil
		}})
		hookCall(t, srv, args, false)
		return seen
	}
	// Ten members fill the list's budget, one with a longer key a
	// violation's: each enum's objects grow by size.
	for _, c := range []struct{ members, key, size int }{{10, 250, 36}, {10, 250, 38}, {10, 250, 46}, {10, 250, 48}, {1, 300, 50}, {1, 300, 52}} {
		t.Run(fmt.Sprintf("members=%d/size=%d", c.members, c.size), func(t *testing.T) {
			var objects, properties []string
			for i := range 19 {
				objects = append(objects, fmt.Sprintf(`{"k%02d":"%s"}`, i, strings.Repeat("a", c.size)))
			}
			arguments := func(n string) string {
				var members []string
				for m := range c.members {
					members = append(members, fmt.Sprintf(`"p%d%s":%s`, m, strings.Repeat("k", c.key), n))
				}
				return "{" + strings.Join(members, ",") + "}"
			}
			for m := range c.members {
				properties = append(properties, fmt.Sprintf(`"p%d%s":{"enum":[9007199254740993,%s]}`, m, strings.Repeat("k", c.key), strings.Join(objects, ",")))
			}
			schema := `{"type":"object","properties":{` + strings.Join(properties, ",") + `}}`
			// 9007199254740995 fails as written, 9007199254740993 as its
			// float64: previews of one length.
			written, judged := failure(schema, arguments("9007199254740995")), failure(schema, arguments("9007199254740993"))
			require.Len(t, judged.Violations, len(written.Violations))
			assert.Equal(t, written.Omitted, judged.Omitted)
			assert.Equal(t, written.Cut, judged.Cut)
			for i := range written.Violations {
				w, j := written.Violations[i], judged.Violations[i]
				assert.Equal(t, w.Message+note, j.Message)
				assert.LessOrEqual(t, len(j.Message), maxValidationMessageBytes)
				w.Message, j.Message, w.Actual.Value, j.Actual.Value = "", "", "", ""
				assert.Equal(t, w, j)
			}
		})
	}
}
