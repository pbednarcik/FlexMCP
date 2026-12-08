package server

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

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

// A member no schema types is judged as written: 1e-400 passes an open bound
// at 0, and its handler binds 0. Only a value typed as number is judged as
// the float64 it binds.
func TestInputValidationUntypedNumberJudgedAsWritten(t *testing.T) {
	srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithInputSchemaValidation())
	srv.AddTools(ratioTool(ratioSchema(""), false))
	assert.Equal(t, "bound=0 getter=0", bindCall(t, srv, `{"ratio":1e-400}`, false))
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
