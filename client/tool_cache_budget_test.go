package client

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/client/transport"
	"github.com/pbednarcik/flexmcp/mcp"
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

// headerChain is the definition of a tool called name whose schema is a
// chain depth deep (see headerChainOf), every level bound to its own header.
// The definition is valid.
func headerChain(name string, depth int) string {
	chain := headerChainOf(depth, func(i int) string { return fmt.Sprintf("H%d", i) })
	return fmt.Sprintf(`{"name":%q,"inputSchema":{"type":"object","properties":{"p":%s}}}`, name, chain)
}

// thresholdDepth is the shallowest headerChain whose bindings a tool named
// with four bytes cannot keep within the byte budget: one level shallower
// they fit. Per wire byte it is the costliest chain the budget refuses.
const thresholdDepth = 991

// requireThresholdDepth checks thresholdDepth against toolBytes.
func requireThresholdDepth(t *testing.T) {
	t.Helper()
	for depth, fits := range map[int]bool{thresholdDepth - 1: true, thresholdDepth: false} {
		tool := listedTools(t, headerChain("t000", depth))[0]
		n := toolBytes(tool.Name, mcp.ExtractParamHeaderBindings(&tool))
		require.Equal(t, fits, n <= maxKnownToolBytes, "depth %d counts %d bytes", depth, n)
	}
}

// listedTools decodes tool definitions as a listing does.
func listedTools(t testing.TB, definitions ...string) []mcp.Tool {
	t.Helper()
	tools := make([]mcp.Tool, len(definitions))
	for i, definition := range definitions {
		require.NoError(t, json.Unmarshal([]byte(definition), &tools[i]))
	}
	return tools
}

// allocatedOnce is the bytes f allocates.
func allocatedOnce(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// readingCost is what a listing allocates reading the schemas of
// definitions before it builds any binding: each read whole, prepared when
// its annotations are tolerated, and its bindings counted against a budget
// of no bytes, which builds none of them. They are read in one run, as a
// listing reads them.
func readingCost(t *testing.T, definitions ...string) uint64 {
	t.Helper()
	tools := listedTools(t, definitions...)
	return allocatedOnce(func() {
		for i := range tools {
			_, _ = bindingsWithin(&tools[i], 0)
		}
	})
}

// headerNames matches an x-mcp-header annotation whose header name is a
// string without escapes, as every definition here writes it.
var headerNames = regexp.MustCompile(`"x-mcp-header":("[^"\\]*")`)

// checkedReadingCost is readingCost for definitions whose annotations are
// not tolerated, checked to hold no build: reading them is no more than
// reading their shadows, in which each annotation's header name is wrapped
// in an array, give or take readingNoise. A shadow is read whole, its
// annotations too, each a little dearer to decode than the name alone, and
// none of them binds, so reading it builds nothing even where bindings
// would be built before they are counted. Both are read from emptied pools
// (see readFromEmptyPools), so that neither is served what the other left.
func checkedReadingCost(t *testing.T, definitions ...string) uint64 {
	t.Helper()
	shadows := make([]string, len(definitions))
	for i, definition := range definitions {
		shadows[i] = headerNames.ReplaceAllString(definition, `"x-mcp-header":[$1]`)
	}
	shadow := readFromEmptyPools(listedTools(t, shadows...), maxKnownToolBytes)
	read := readFromEmptyPools(listedTools(t, definitions...), 0)
	require.LessOrEqual(t, read, shadow+readingNoise, "reading the schemas builds no binding")
	return readingCost(t, definitions...)
}

// readFromEmptyPools is what reading tools allocates, their bindings built
// within budget bytes, from pools emptied by two collections: the first
// sets aside what the pools hold, the second frees it. No collection runs
// during the read, so none takes from the pools what the read put in them,
// and each read fills them alike.
func readFromEmptyPools(tools []mcp.Tool, budget int) uint64 {
	runtime.GC()
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	return allocatedOnce(func() {
		for i := range tools {
			_, _ = bindingsWithin(&tools[i], budget)
		}
	})
}

// readingNoise is how far a read from emptied pools may come above its
// shadow's. It comes below it: by the same bytes run after run on one
// schema, and by 2 MiB or more on each page here, varying by up to 4 MiB
// from run to run. A read that built a tool's bindings would come above by
// them.
const readingNoise = 1 << 20

// pageCeiling is what toolBindings may allocate on a page whose schemas cost
// reading to read: that, and one budget of bindings built and kept, with as
// much again for the slices holding them. It scales with no other cost, such
// as validation's.
func pageCeiling(reading uint64) uint64 {
	return reading + 2*maxKnownToolBytes
}

// pageCost is what toolBindings allocates on the tools definitions list,
// logged with what it kept beside the cost of reading them, and the
// bindings it kept.
func pageCost(t *testing.T, definitions ...string) (map[string][]mcp.ParamHeaderBinding, uint64) {
	t.Helper()
	tools := listedTools(t, definitions...)
	for i := range tools {
		require.NoError(t, mcp.ValidateParamHeaderAnnotations(&tools[i]), "%s is a valid definition", tools[i].Name)
	}
	var kept map[string][]mcp.ParamHeaderBinding
	allocated := allocatedOnce(func() { kept = toolBindings(tools) })
	size := 0
	for name, bindings := range kept {
		size += toolBytes(name, bindings)
	}
	t.Logf("%d tools: allocated %d KB, reading them %d KB; kept %d tools of %d KB",
		len(tools), allocated>>10, readingCost(t, definitions...)>>10, len(kept), size>>10)
	return kept, allocated
}

// A server picks how deep the header bindings of the tools it lists go. A
// page of tools whose bindings could never fit the byte budget costs the
// client what reading their schemas costs, however deep the chains: the
// bindings are counted before any is built, and none is.
func TestAListingPastTheByteBudgetCostsWhatReadingItCosts(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	const depth, deep = 4000, 8
	definitions := make([]string, deep)
	for i := range definitions {
		definitions[i] = headerChain(fmt.Sprintf("deep%d", i), depth)
	}
	kept, allocated := pageCost(t, definitions...)
	assert.Empty(t, kept, "no tool fits the budget")
	assert.LessOrEqual(t, allocated, pageCeiling(checkedReadingCost(t, definitions...)), "a page of %d tools past the budget", deep)
}

// The costliest page per wire byte is one of tools each just past the byte
// budget: it builds none of their bindings.
func TestAPageJustPastTheByteBudgetBuildsNoBindings(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	requireThresholdDepth(t)
	definitions := make([]string, 64)
	for i := range definitions {
		definitions[i] = headerChain(fmt.Sprintf("t%03d", i), thresholdDepth)
	}
	kept, allocated := pageCost(t, definitions...)
	assert.Empty(t, kept, "no tool fits the budget")
	assert.LessOrEqual(t, allocated, pageCeiling(checkedReadingCost(t, definitions...)), "a page of tools just past the budget")
}

// The byte budget counts a tool's name too: tools whose bindings fit the
// budget only without their long names are counted and refused, not built.
func TestToolsWhoseNamesTakeThemPastTheByteBudgetAreNotBuilt(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	long := strings.Repeat("n", 20000)
	one := listedTools(t, headerChain("t000"+long, thresholdDepth-1))[0]
	n := toolBytes(one.Name, mcp.ExtractParamHeaderBindings(&one))
	require.Greater(t, n, maxKnownToolBytes, "the bindings do not fit with the name")
	require.LessOrEqual(t, n-len(one.Name), maxKnownToolBytes, "the bindings fit without the name")
	definitions := make([]string, 64)
	for i := range definitions {
		definitions[i] = headerChain(fmt.Sprintf("t%03d", i)+long, thresholdDepth-1)
	}
	kept, allocated := pageCost(t, definitions...)
	assert.Empty(t, kept, "no tool fits the budget")
	assert.LessOrEqual(t, allocated, pageCeiling(checkedReadingCost(t, definitions...)), "a page of long-named tools")
}

// toleratedTool is the definition of a tool called name whose annotations are
// tolerated, as its schema holds a boolean property: a zone bound to Zone
// beside a chain depth deep, every level bound to the one header Dup, which
// therefore binds nowhere.
func toleratedTool(name string, depth int) string {
	shared := headerChainOf(depth, func(int) string { return "Dup" })
	return fmt.Sprintf(`{"name":%q,"inputSchema":{"type":"object","properties":{"b":true,`+
		`"zone":{"type":"string","x-mcp-header":"Zone"},"p":%s}}}`, name, shared)
}

// A tolerated tool's bindings are counted as they are kept, without those
// sharing a header name: a page of tolerated tools, each with a chain of
// such bindings that would take most of the budget, builds none of the
// chains, and keeps each tool's zone.
func TestAToleratedPageBuildsOnlyTheBindingsItKeeps(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	definitions := make([]string, 64)
	for i := range definitions {
		definitions[i] = toleratedTool(fmt.Sprintf("t%03d", i), thresholdDepth-1)
	}
	kept, allocated := pageCost(t, definitions...)
	assert.Len(t, kept, len(definitions), "each tool keeps its zone")
	assert.Equal(t, []mcp.ParamHeaderBinding{{Path: []string{"zone"}, Header: "Zone"}}, kept["t000"])
	assert.LessOrEqual(t, allocated, pageCeiling(readingCost(t, definitions...)), "a page of tolerated tools")
}

// A tolerated tool's preparation reads the types of each annotated property
// and counts each header name it may bind, so a tolerated page costs that
// too: one of chains binding distinct upper-case header names, past the
// budget, and one of tools whose many annotations bind nothing.
func TestAToleratedPageCostsWhatPreparingItCosts(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	for name, tool := range map[string]func(string) string{
		"distinct upper-case chains": func(name string) string {
			chain := headerChainOf(940, func(i int) string { return fmt.Sprintf("HDRX%05d", i) })
			return fmt.Sprintf(`{"name":%q,"inputSchema":{"type":"object","properties":{"b":true,`+
				`"zone":{"type":"string","x-mcp-header":"ZONE"},"p":%s}}}`, name, chain)
		},
		"annotations binding nothing": func(name string) string {
			var b strings.Builder
			fmt.Fprintf(&b, `{"name":%q,"inputSchema":{"type":"object","properties":{"b":true`, name)
			for i := range 3000 {
				fmt.Fprintf(&b, `,"p%d":{"type":{},"x-mcp-header":"HDRX%05d"}`, i, i)
			}
			b.WriteString(`}}}`)
			return b.String()
		},
	} {
		t.Run(name, func(t *testing.T) {
			definitions := make([]string, 64)
			for i := range definitions {
				definitions[i] = tool(fmt.Sprintf("t%03d", i))
			}
			_, allocated := pageCost(t, definitions...)
			assert.LessOrEqual(t, allocated, pageCeiling(readingCost(t, definitions...)), "a page of %s", name)
		})
	}
}

// wideTool is the definition of a tool called name whose schema binds n
// properties of type typ, each to its own short header, beside a property
// that is a boolean subschema when tolerated and an empty one when not.
func wideTool(name string, n int, typ string, tolerated bool) string {
	first := `"a":{}`
	if tolerated {
		first = `"b":true`
	}
	var b strings.Builder
	fmt.Fprintf(&b, `{"name":%q,"inputSchema":{"type":"object","properties":{%s`, name, first)
	for i := range n {
		fmt.Fprintf(&b, `,"p%d":{"type":%s,"x-mcp-header":"h%d"}`, i, typ, i)
	}
	b.WriteString(`}}}`)
	return b.String()
}

// Bindings that fit the budget are built in what they take, not in slices
// grown one binding at a time: one tool of many bindings, nearly the whole
// budget, and a tolerated page whose tools fit until the budget is taken.
func TestBindingsThatFitAreBuiltInWhatTheyTake(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	t.Run("one wide tool", func(t *testing.T) {
		definition := wideTool("w", 110000, `"string"`, false)
		kept, allocated := pageCost(t, definition)
		require.Len(t, kept["w"], 110000)
		assert.LessOrEqual(t, allocated, pageCeiling(checkedReadingCost(t, definition)), "one tool of 110000 bindings")
	})
	t.Run("a tolerated page of wide tools", func(t *testing.T) {
		definitions := make([]string, 64)
		for i := range definitions {
			definitions[i] = wideTool(fmt.Sprintf("t%03d", i), 3000, `["string","integer","boolean"]`, true)
		}
		kept, allocated := pageCost(t, definitions...)
		require.NotEmpty(t, kept)
		require.Less(t, len(kept), len(definitions), "the budget is taken")
		assert.LessOrEqual(t, allocated, pageCeiling(readingCost(t, definitions...)), "a tolerated page of wide tools")
	})
}

// A server can list one name many times on a page, each listing filling
// the byte budget alone: only the last listing is read, so the page costs
// what reading one schema costs and one budget of bindings at most.
func TestAPageListingOneNameOftenBuildsItsBindingsOnce(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	requireThresholdDepth(t)
	definitions := make([]string, 64)
	for i := range definitions {
		definitions[i] = headerChain("t000", thresholdDepth-1)
	}
	kept, allocated := pageCost(t, definitions...)
	assert.Len(t, kept, 1)
	assert.Contains(t, kept, "t000")
	limit := pageCeiling(checkedReadingCost(t, definitions[0]))
	assert.LessOrEqual(t, allocated, limit, "a page listing one name %d times", len(definitions))
}

// A tool's bindings are built within what is left of the byte budget: after
// a tool that takes most of it, the deep tools listed after it, each of
// which would fit alone, are counted and refused, not built.
func TestToolsPastWhatIsLeftOfTheByteBudgetAreNotBuilt(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	requireThresholdDepth(t)
	definitions := []string{headerChain("big", thresholdDepth-1)}
	for i := range 63 {
		definitions = append(definitions, headerChain(fmt.Sprintf("d%02d", i), 300))
	}
	kept, allocated := pageCost(t, definitions...)
	assert.Equal(t, []string{"big"}, slices.Collect(maps.Keys(kept)), "only the first tool fits")
	assert.LessOrEqual(t, allocated, pageCeiling(checkedReadingCost(t, definitions...)), "a page past what is left of the budget")
}

// A schema holding a boolean subschema is tolerated: it binds only the
// annotations the validator would accept, and none sharing a header name.
// The byte budget counts what it keeps, so a tool whose shared bindings
// alone would pass the budget is kept with the others, and a call to it
// mirrors their headers.
func TestAToleratedToolIsCountedAsItIsKept(t *testing.T) {
	const depth = 1041
	tool := listedTools(t, toleratedTool("tol", depth))[0]
	require.NoError(t, mcp.ValidateParamHeaderAnnotations(&tool), "the schema is tolerated")
	zone := []mcp.ParamHeaderBinding{{Path: []string{"zone"}, Header: "Zone"}}
	require.Equal(t, zone, mcp.ExtractParamHeaderBindings(&tool))
	untolerated := listedTools(t, strings.Replace(toleratedTool("tol", depth), `"b":true,`, "", 1))[0]
	require.Greater(t, toolBytes("tol", mcp.ExtractParamHeaderBindings(&untolerated)), maxKnownToolBytes,
		"the shared bindings pass the budget")

	assert.Equal(t, map[string][]mcp.ParamHeaderBinding{"tol": zone}, toolBindings([]mcp.Tool{tool}))
}

// The byte budget is taken by each name's last listing alone: an earlier
// listing holds no room. So a tool listed between a name's listings may fit
// where that room would have refused it, and the name's last listing may
// then not fit.
func TestAnEarlierListingHoldsNoRoomInTheByteBudget(t *testing.T) {
	const depth = 640
	big := func(name string) string { return headerChain(name, depth) }
	one := listedTools(t, big("B"))[0]
	n := toolBytes("B", mcp.ExtractParamHeaderBindings(&one))
	require.True(t, 2*n <= maxKnownToolBytes && 3*n > maxKnownToolBytes, "two such tools fit, three do not: %d bytes each", n)

	kept := toolBindings(listedTools(t, big("D"), big("C"), big("B"), big("C")))
	assert.Equal(t, []string{"B", "D"}, slices.Sorted(maps.Keys(kept)), "C's last listing finds the budget taken")

	kept = toolBindings(listedTools(t, big("A"), big("B"), big("C"), boundTool("A")))
	assert.Equal(t, []string{"A", "B", "C"}, slices.Sorted(maps.Keys(kept)), "C fits beside A's last listing")
}

// A name listed twice keeps its last listing, also when the cache is full
// before it: the earlier listing takes no room, so the last one is kept. A
// last listing past maxKnownTools distinct names keeps nothing.
func TestANameListedTwiceKeepsItsLastListing(t *testing.T) {
	definitions := make([]string, 0, maxKnownTools+2)
	for i := range maxKnownTools {
		definitions = append(definitions, boundTool(fmt.Sprintf("n%04d", i)))
	}
	other := strings.Replace(boundTool("n0000"), `"Region"`, `"Other"`, 1)

	kept := toolBindings(listedTools(t, append(definitions, headerChain("deep", 4000), other)...))
	assert.Len(t, kept, maxKnownTools)
	assert.Equal(t, []mcp.ParamHeaderBinding{{Path: []string{"region"}, Header: "Other"}}, kept["n0000"])

	kept = toolBindings(listedTools(t, append(definitions, boundTool("fresh"), other)...))
	assert.Len(t, kept, maxKnownTools)
	assert.Contains(t, kept, "fresh", "the earlier listing of n0000 took no room")
	assert.NotContains(t, kept, "n0000", "its last listing is past the cap")
}

// A tool whose bindings pass the byte budget is listed as any valid tool is,
// and the cache keeps nothing of it, as of any tool that does not fit: a call
// to it mirrors no header. The tools beside it are kept.
func TestAToolPastTheByteBudgetIsListedButNotKept(t *testing.T) {
	page := `{"tools":[` + headerChain("deep", 4000) + `,` + boundTool("a") + `]}`
	c := connectHTTPScripted(t, modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		return resultResponse(request, page), nil
	}))
	result, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	names := make([]string, 0, len(result.Tools))
	for _, tool := range result.Tools {
		names = append(names, tool.Name)
	}
	assert.Equal(t, []string{"deep", "a"}, names, "both tools are listed")
	assert.False(t, knows(c, "deep"), "the tool past the budget is not kept")
	assert.True(t, knows(c, "a"))
	countedToolBytes(t, c)
}

// A page of tools whose schemas hold no x-mcp-header key costs the tool
// cache nothing: no schema is encoded to look for one, and no listing is
// indexed.
func TestAPageWithoutAnnotationsCostsTheToolCacheNothing(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	definitions := make([]string, 50)
	for i := range definitions {
		definitions[i] = fmt.Sprintf(`{"name":"tool%03d","inputSchema":{"type":"object",`+
			`"properties":{"region":{"type":"string","description":"the region"},"zone":{"type":"string"}},"required":["region"]}}`, i)
	}
	tools := listedTools(t, definitions...)
	require.Empty(t, toolBindings(tools))
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = toolBindings(tools) }))
}

// A page of ordinary tools, a few bindings each, costs 305 allocations, each
// header decoded once.
func TestAnOrdinaryPageCostsNoMoreWithTheBindingBudget(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	tools := listedTools(t, boundTool("a"), boundTool("b"), deepTool("c", 3, 4))
	require.Len(t, toolBindings(tools), 3)
	allocs := testing.AllocsPerRun(1000, func() { _ = toolBindings(tools) })
	assert.LessOrEqual(t, allocs, 305.0, "allocations of an ordinary page")
}

// The budget a tool's bindings are built within counts them as toolBytes
// does: bindings that take exactly what is left are read whole, and with a
// byte less the tool is refused, so the walk refuses no tool the cache would
// keep and builds none whole that it would refuse.
func TestTheBindingBudgetCountsAsToolBytes(t *testing.T) {
	for _, definition := range []string{
		boundTool("a"),
		deepTool("deep", 40, 7),
		headerChain("chain", 60),
		`{"name":"long","inputSchema":{"type":"object","properties":{"` + strings.Repeat("x", 1000) +
			`":{"type":"string","x-mcp-header":"` + strings.Repeat("H", 500) + `"}}}}`,
	} {
		tool := listedTools(t, definition)[0]
		whole := mcp.ExtractParamHeaderBindings(&tool)
		require.NotEmpty(t, whole, tool.Name)
		left := toolBytes(tool.Name, whole) - len(tool.Name)
		bindings, fits := bindingsWithin(&tool, left)
		assert.True(t, fits, "%s within %d bytes", tool.Name, left)
		assert.ElementsMatch(t, whole, bindings, tool.Name)
		bindings, fits = bindingsWithin(&tool, left-1)
		assert.False(t, fits, "%s within %d bytes", tool.Name, left-1)
		assert.Nil(t, bindings, tool.Name)
	}

	none := listedTools(t, `{"name":"none","inputSchema":{"type":"object","properties":{"a":{"type":"string"}}}}`)[0]
	bindings, fits := bindingsWithin(&none, -1)
	assert.True(t, fits, "a tool without bindings fits any budget")
	assert.Nil(t, bindings)
}
