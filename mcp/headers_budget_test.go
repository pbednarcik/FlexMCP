package mcp

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// headerChainOf is a chain property depth deep, every level a string
// property bound to header(i) that nests the next through properties under
// "p": its bindings' paths take the square of its depth.
func headerChainOf(depth int, header func(int) string) string {
	var b strings.Builder
	for i := range depth {
		fmt.Fprintf(&b, `{"type":"string","x-mcp-header":%q,"properties":{"p":`, header(i))
	}
	b.WriteString(`{"type":"string"}`)
	b.WriteString(strings.Repeat(`}}`, depth))
	return b.String()
}

// headerChainSchema is a valid schema holding a chain depth deep (see
// headerChainOf), every level bound to its own header.
func headerChainSchema(depth int) json.RawMessage {
	chain := headerChainOf(depth, func(i int) string { return fmt.Sprintf("H%d", i) })
	return json.RawMessage(`{"type":"object","properties":{"p":` + chain + `}}`)
}

// testBindingBudget is the budget the bounded read is given here, the
// client's tool cache budget.
const testBindingBudget = 8 << 20

// countSlack is what a bounded read may allocate past reading the schema
// when it builds nothing: the count allocates nothing, so a read that builds
// the bindings of a chain past the budget passes it many times over.
const countSlack = 1 << 20

// A bounded read counts a tool's bindings before it builds any, and refuses
// the tool once the count passes the budget: past the budget it costs what
// reading the schema costs, however deep the chain.
func TestParamHeaderBindingsStopPastTheirBudget(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	for _, depth := range []int{1000, 2000, 4000} {
		tool := &Tool{Name: "deep", RawInputSchema: headerChainSchema(depth)}
		require.NoError(t, ValidateParamHeaderAnnotations(tool))
		bindings, ok := extractParamHeaderBindingsWithin(tool, testBindingBudget)
		assert.False(t, ok, "depth %d: past the budget", depth)
		assert.Nil(t, bindings, "depth %d: past the budget", depth)

		reading := allocatedBytes(func() { _ = bindableProperties(tool) })
		bounded := allocatedBytes(func() { _, _ = extractParamHeaderBindingsWithin(tool, testBindingBudget) })
		t.Logf("depth %d, %d KB: the bounded read allocated %d KB, reading %d KB", depth, len(tool.RawInputSchema)>>10, bounded>>10, reading>>10)
		assert.LessOrEqual(t, bounded, reading+countSlack, "depth %d", depth)
	}
}

// toleratedChainSchema is a schema whose annotations are tolerated, as it
// holds a boolean property: a zone bound to Zone beside a chain depth deep,
// every level bound to the one header Dup, which therefore binds nowhere.
func toleratedChainSchema(depth int) json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"b":true,` +
		`"zone":{"type":"string","x-mcp-header":"Zone"},"p":` + headerChainOf(depth, func(int) string { return "Dup" }) + `}}`)
}

// A tolerated schema's bindings are counted as they are kept, without the
// ones sharing a header name: a chain of those, which alone would fit the
// budget, is neither counted nor built, and the read costs what reading
// the schema costs.
func TestAToleratedSchemaBuildsOnlyTheBindingsItKeeps(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	tool := &Tool{Name: "tolerated", RawInputSchema: toleratedChainSchema(900)}
	require.NoError(t, ValidateParamHeaderAnnotations(tool), "the schema is tolerated")
	want := []ParamHeaderBinding{{Path: []string{"zone"}, Header: "Zone"}}
	bindings, ok := extractParamHeaderBindingsWithin(tool, bindingBytes(want))
	assert.True(t, ok, "the zone binding alone is counted")
	assert.Equal(t, want, bindings)

	reading := allocatedBytes(func() { _ = bindableProperties(tool) })
	bounded := allocatedBytes(func() { _, _ = extractParamHeaderBindingsWithin(tool, testBindingBudget) })
	t.Logf("%d KB: the bounded read allocated %d KB, reading %d KB", len(tool.RawInputSchema)>>10, bounded>>10, reading>>10)
	assert.LessOrEqual(t, bounded, reading+countSlack)
}

// Within its budget the bounded read binds what the whole one does.
func TestParamHeaderBindingsWithinTheirBudgetAreTheWholeOnes(t *testing.T) {
	for name, tool := range map[string]*Tool{
		"ordinary":           headerTool(),
		"a chain":            {Name: "chain", RawInputSchema: headerChainSchema(100)},
		"a deep leaf":        {Name: "leaf", RawInputSchema: deepHeaderSchema(100)},
		"a boolean property": {Name: "boolean", RawInputSchema: json.RawMessage(`{"type":"object","properties":{"b":true,"zone":{"type":"string","x-mcp-header":"Zone"},"z":{"type":"object","x-mcp-header":"Zone2"}}}`)},
		"no bindings":        {Name: "none", RawInputSchema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`)},
	} {
		bindings, ok := extractParamHeaderBindingsWithin(tool, testBindingBudget)
		assert.True(t, ok, name)
		assert.ElementsMatch(t, ExtractParamHeaderBindings(tool), bindings, name)
	}
}

// An ordinary tool's bindings cost 80 allocations, each header decoded
// once, and the same with a budget as without one.
func TestParamHeaderBindingsOfAnOrdinaryToolCostTheSameWithABudget(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	tool := headerTool()
	whole := testing.AllocsPerRun(1000, func() { _ = ExtractParamHeaderBindings(tool) })
	bounded := testing.AllocsPerRun(1000, func() { _, _ = extractParamHeaderBindingsWithin(tool, testBindingBudget) })
	assert.LessOrEqual(t, whole, 80.0, "allocations of an ordinary tool's bindings")
	assert.Equal(t, whole, bounded)
}

// bindingBytes is what bindings take as a client's tool cache counts them,
// past the tool's name: each binding, its header's bytes, and each element
// of its path with its string header.
func bindingBytes(bindings []ParamHeaderBinding) int {
	n := 0
	for _, binding := range bindings {
		n += int(unsafe.Sizeof(binding)) + len(binding.Header)
		for _, element := range binding.Path {
			n += int(unsafe.Sizeof(element)) + len(element)
		}
	}
	return n
}

// countShapes is the walk corpus, with chains, a wide schema, multi-byte
// names and a tolerated chain sharing one header name beside it.
func countShapes() map[string]string {
	shapes := headerWalkCorpus()
	shapes["a chain"] = string(headerChainSchema(60))
	shapes["a deep leaf"] = string(deepHeaderSchema(60))
	shapes["multi-byte names"] = `{"type":"object","properties":{"日本":{"type":"object","x-mcp-header":"Ja",` +
		`"properties":{"😀":{"type":"string","x-mcp-header":"Emoji"},"":{"type":"string","x-mcp-header":"Empty"}}},` +
		`"é":{"type":"string","x-mcp-header":"E"}}}`
	wide := make([]string, 200)
	for i := range wide {
		wide[i] = fmt.Sprintf(`"w%d":{"type":"integer","x-mcp-header":"W%d"}`, i, i)
	}
	shapes["a wide schema"] = `{"type":"object","properties":{` + strings.Join(wide, ",") + `}}`
	shapes["a tolerated chain sharing a header"] = `{"type":"object","properties":{"b":true,` +
		`"zone":{"type":"string","x-mcp-header":"Zone"},"p":` + headerChainOf(40, func(int) string { return "Dup" }) + `}}`
	return shapes
}

// What a bounded read counts before it builds is what is kept, byte for
// byte, on every shape, a tolerated one too: the bindings fit a budget of
// exactly that many bytes and no fewer, and within it the read binds what
// the whole one does.
func TestParamHeaderBindingCountIsWhatTheBuildHolds(t *testing.T) {
	counted := 0
	for name, raw := range countShapes() {
		tool := &Tool{Name: "t", RawInputSchema: json.RawMessage(raw)}
		kept := bindingBytes(ExtractParamHeaderBindings(tool))
		props := bindableProperties(tool)
		c := paramHeaderCount{left: kept}
		assert.True(t, c.count(props, 0, 0), "%s within %d bytes", name, kept)
		assert.Zero(t, c.left, "%s within %d bytes", name, kept)
		if kept > 0 {
			counted++
			c = paramHeaderCount{left: kept - 1}
			assert.False(t, c.count(props, 0, 0), "%s within %d bytes", name, kept-1)
		}

		bindings, ok := extractParamHeaderBindingsWithin(tool, kept)
		assert.True(t, ok, name)
		assert.ElementsMatch(t, ExtractParamHeaderBindings(tool), bindings, name)
	}
	assert.Greater(t, counted, 20, "shapes with bindings")
}

// Counting a tool's bindings allocates nothing, whether they fit the budget
// or pass it, of a tolerated schema too once its headers are read.
func TestParamHeaderBindingCountAllocatesNothing(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	for name, schema := range map[string]json.RawMessage{
		"a chain":                 headerChainSchema(100),
		"a chain past the budget": headerChainSchema(4000),
		"a tolerated chain":       toleratedChainSchema(1000),
	} {
		props := bindableProperties(&Tool{Name: "t", RawInputSchema: schema})
		require.NotEmpty(t, props, name)
		allocs := testing.AllocsPerRun(10, func() {
			c := paramHeaderCount{left: testBindingBudget}
			_ = c.count(props, 0, 0)
		})
		assert.Zero(t, allocs, name)
	}
}

// Each binding's path is its own: the bindings share one slice of path
// elements, but appending to one path leaves the paths after it as they
// were.
func TestParamHeaderBindingPathsAreTheirOwn(t *testing.T) {
	for name, tool := range map[string]*Tool{
		"a chain":  {Name: "t", RawInputSchema: headerChainSchema(20)},
		"ordinary": headerTool(),
	} {
		bindings := ExtractParamHeaderBindings(tool)
		require.Greater(t, len(bindings), 1, name)
		for _, binding := range bindings {
			_ = append(binding.Path, "appended")
		}
		assert.ElementsMatch(t, ExtractParamHeaderBindings(tool), bindings, name)
	}
}

// A count that stopped before its first binding sizes no slice, but the
// build still holds every binding: the counts are capacities only.
func TestParamHeaderBindingsBuiltAfterAStoppedCountAreTheWholeOnes(t *testing.T) {
	tool := headerTool()
	props := bindableProperties(tool)
	c := paramHeaderCount{left: 0}
	require.False(t, c.count(props, 0, 0), "no binding fits no bytes")
	require.Zero(t, c.bindings)
	assert.ElementsMatch(t, ExtractParamHeaderBindings(tool), c.build(props))
}

// A binding beside a deep chain of properties that binds nothing is built
// in the three slices, once each: its own, as counted, and the walk's place,
// a string header for each level of the schema.
func TestParamHeaderBindingBesideADeepChainIsBuiltInTheSlicesCounted(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	const levels = 4900
	chain := strings.Repeat(`{"type":"object","properties":{"p":`, levels) + `{"type":"string"}` + strings.Repeat(`}}`, levels)
	tool := &Tool{Name: "d", RawInputSchema: json.RawMessage(
		`{"type":"object","properties":{"h":{"type":"string","x-mcp-header":"H"},"c":` + chain + `}}`)}
	props := bindableProperties(tool)
	c := paramHeaderCount{left: testBindingBudget}
	require.True(t, c.count(props, 0, 0))
	require.Equal(t, 1, c.bindings)
	counted := uint64(testBindingBudget - c.left)
	assert.Equal(t, 3.0, testing.AllocsPerRun(10, func() { _ = c.build(props) }), "the three slices, once each")
	place := uint64((levels + 1) * pathElementSize)
	assert.LessOrEqual(t, allocatedBytes(func() { _ = c.build(props) }), counted+place+8<<10,
		"%d bytes counted, beside a walk %d levels deep", counted, levels+1)
}

// A budget of the largest int binds what the whole read does, at its cost:
// no sum counting it wraps, so the slices are built in what they take.
func TestParamHeaderBindingsWithinTheLargestBudgetAreTheWholeOnes(t *testing.T) {
	for name, tool := range map[string]*Tool{
		"a chain":  {Name: "t", RawInputSchema: headerChainSchema(20)},
		"ordinary": headerTool(),
	} {
		bindings, ok := extractParamHeaderBindingsWithin(tool, math.MaxInt)
		assert.True(t, ok, name)
		assert.ElementsMatch(t, ExtractParamHeaderBindings(tool), bindings, name)
		if !raceEnabled {
			whole := testing.AllocsPerRun(100, func() { _ = ExtractParamHeaderBindings(tool) })
			largest := testing.AllocsPerRun(100, func() { _, _ = extractParamHeaderBindingsWithin(tool, math.MaxInt) })
			assert.Equal(t, whole, largest, name)
		}
	}
}
