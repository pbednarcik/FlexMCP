package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/client/transport"
	"github.com/pbednarcik/flexmcp/mcp"
)

// toolPage is a tools/list result listing n tools named prefix0 to
// prefix(n-1), each bound to a header, naming next as its cursor unless it
// is empty.
func toolPage(prefix string, n int, next string) string {
	var b strings.Builder
	b.WriteString(`{"tools":[`)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(boundTool(fmt.Sprintf("%s%d", prefix, i)))
	}
	b.WriteByte(']')
	if next != "" {
		fmt.Fprintf(&b, `,"nextCursor":%q`, next)
	}
	b.WriteByte('}')
	return b.String()
}

// knownToolCount is the number of tools c keeps.
func knownToolCount(c *Client) int {
	c.toolsMu.RLock()
	defer c.toolsMu.RUnlock()
	return len(c.knownTools)
}

// connectHTTPScripted starts and initializes a client over a scripted
// connection that mirrors headers, so it keeps a tool cache.
func connectHTTPScripted(t *testing.T, respond func(context.Context, int, transport.JSONRPCRequest) (*transport.JSONRPCResponse, error)) *Client {
	t.Helper()
	c := NewClient(&scriptedHTTPTransport{scriptedTransport{respond: respond}})
	require.NoError(t, c.Start(t.Context()))
	_, err := c.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)
	return c
}

// heldToolBytes is the bytes of the names, headers and paths c keeps,
// counted apart from toolBytes.
func heldToolBytes(c *Client) int {
	c.toolsMu.RLock()
	defer c.toolsMu.RUnlock()
	n := 0
	for name, bindings := range c.knownTools {
		n += len(name)
		for _, binding := range bindings {
			n += len(binding.Header)
			for _, element := range binding.Path {
				n += len(element)
			}
		}
	}
	return n
}

// countedToolBytes is what c counts its cache to hold, after checking that
// the count is the sum of toolBytes over the cache.
func countedToolBytes(t *testing.T, c *Client) int {
	t.Helper()
	c.toolsMu.RLock()
	defer c.toolsMu.RUnlock()
	sum := 0
	for name, bindings := range c.knownTools {
		sum += toolBytes(name, bindings)
	}
	require.Equal(t, sum, c.knownToolBytes, "the byte count is the sum over the cache")
	return c.knownToolBytes
}

// deepTool is the definition of a tool called name whose schema is a chain
// depth objects deep, each nesting property named with nameLen bytes, with a
// header-bound leaf at every level. Its bindings share their path prefixes,
// so what toolBytes counts grows with the square of its depth: a short
// definition fills the byte budget.
func deepTool(name string, depth, nameLen int) string {
	nest := strings.Repeat("n", nameLen)
	var b strings.Builder
	fmt.Fprintf(&b, `{"name":%q,"inputSchema":{"type":"object"`, name)
	for k := range depth {
		fmt.Fprintf(&b, `,"properties":{"h":{"type":"string","x-mcp-header":"H%d"},%q:{"type":"object"`, k, nest)
	}
	b.WriteString(strings.Repeat(`}}`, depth))
	b.WriteString(`}}`)
	return b.String()
}

// definedBindings is the header bindings of the tool definition given.
func definedBindings(t *testing.T, definition string) []mcp.ParamHeaderBinding {
	t.Helper()
	var tool mcp.Tool
	require.NoError(t, json.Unmarshal([]byte(definition), &tool))
	return mcp.ExtractParamHeaderBindings(&tool)
}

// A server picks the names it lists: paging through more fresh names than
// the cap keeps the cache at the cap, and the page just listed is known.
func TestPagingPastTheCapKeepsTheToolCacheBounded(t *testing.T) {
	const perPage, pages = 1000, 6
	listed := 0
	c := connectHTTPScripted(t, modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		listed++
		return resultResponse(request, toolPage(fmt.Sprintf("p%d_", listed), perPage, fmt.Sprintf("c%d", listed))), nil
	}))

	for range pages {
		_, err := c.ListToolsByPage(t.Context(), mcp.ListToolsRequest{})
		require.NoError(t, err)
		require.LessOrEqual(t, knownToolCount(c), maxKnownTools, "the cache passed the cap after page %d", listed)
	}
	assert.Equal(t, maxKnownTools, knownToolCount(c), "only as many entries go as the last page needs")
	for i := range perPage {
		if !knows(c, fmt.Sprintf("p%d_%d", pages, i)) {
			t.Fatalf("p%d_%d from the last page is not known", pages, i)
		}
	}
}

// A whole listing of more tools than the cap keeps its first maxKnownTools,
// in listing order, across its pages.
func TestAWholeListingPastTheCapKeepsItsFirstTools(t *testing.T) {
	const perPage = 3000
	c := connectHTTPScripted(t, pagedListingScript(map[string]string{
		"":   toolPage("a", perPage, "p2"),
		"p2": toolPage("b", perPage, ""),
	}))

	result, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	require.Len(t, result.Tools, 2*perPage, "the caller gets the whole list")

	assert.Equal(t, maxKnownTools, knownToolCount(c))
	assert.True(t, knows(c, "a0"), "the first tool is known")
	last := fmt.Sprintf("b%d", maxKnownTools-perPage-1)
	assert.True(t, knows(c, last), "%s, the last tool within the cap, is known", last)
	past := fmt.Sprintf("b%d", maxKnownTools-perPage)
	assert.False(t, knows(c, past), "%s, the first tool past the cap, is not known", past)
}

// A single page of more tools than the cap keeps its first maxKnownTools.
func TestASinglePagePastTheCapKeepsItsFirstTools(t *testing.T) {
	c := connectHTTPScripted(t, modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		return resultResponse(request, toolPage("t", maxKnownTools+500, "")), nil
	}))

	result, err := c.ListToolsByPage(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	require.Len(t, result.Tools, maxKnownTools+500, "the caller gets the whole page")

	assert.Equal(t, maxKnownTools, knownToolCount(c))
	assert.True(t, knows(c, "t0"), "the first tool is known")
	assert.True(t, knows(c, fmt.Sprintf("t%d", maxKnownTools-1)), "the last tool within the cap is known")
	assert.False(t, knows(c, fmt.Sprintf("t%d", maxKnownTools)), "the first tool past the cap is not known")
}

// A ListTools walk that does not reach its last page keeps nothing of its
// pages: the cache stays as the last listing left it.
func TestAFailedToolListingLeavesTheToolCache(t *testing.T) {
	pageErr := errors.New("page 2 unavailable")
	tests := []struct {
		name string
		// cancels ends the walk's context as its first page is answered.
		cancels bool
		second  func(request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error)
		wantErr error
	}{
		{
			name: "a repeated cursor",
			second: func(request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
				return resultResponse(request, toolPage("late", 3, "p2")), nil
			},
			wantErr: ErrRepeatedListCursor,
		},
		{
			name: "a transport error",
			second: func(transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
				return nil, pageErr
			},
			wantErr: pageErr,
		},
		{
			name:    "a cancelled context",
			cancels: true,
			second: func(transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
				return nil, errors.New("the second page is not requested")
			},
			wantErr: context.Canceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			listed := 0
			c := connectHTTPScripted(t, modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
				listed++
				var params struct {
					Cursor string `json:"cursor"`
				}
				encoded, err := json.Marshal(request.Params)
				if err != nil {
					return nil, err
				}
				if err := json.Unmarshal(encoded, &params); err != nil {
					return nil, err
				}
				switch {
				case listed == 1:
					return resultResponse(request, toolPage("kept", 3, "")), nil
				case params.Cursor == "":
					if tt.cancels {
						cancel()
					}
					return resultResponse(request, toolPage("fresh", 3, "p2")), nil
				default:
					return tt.second(request)
				}
			}))

			_, err := c.ListTools(ctx, mcp.ListToolsRequest{})
			require.NoError(t, err)
			require.True(t, knows(c, "kept0"), "kept0 is known after the first listing")

			_, err = c.ListTools(ctx, mcp.ListToolsRequest{})
			require.ErrorIs(t, err, tt.wantErr)
			assert.True(t, knows(c, "kept0"), "a failed walk forgets nothing")
			assert.False(t, knows(c, "fresh0"), "a failed walk keeps nothing of its first page")
			assert.Equal(t, 3, knownToolCount(c))
		})
	}
}

// A page that overlaps a full cache, half its names known and half fresh,
// keeps the cache at the cap: only as many entries go as the fresh names
// need, and every name on the page is known.
func TestAnOverlappingPageAtTheCap(t *testing.T) {
	full := toolPage("a", maxKnownTools, "more")
	overlap := `{"tools":[` + strings.TrimSuffix(strings.TrimPrefix(toolPage("a", 1000, ""), `{"tools":[`), `]}`) +
		`,` + strings.TrimSuffix(strings.TrimPrefix(toolPage("b", 1000, ""), `{"tools":[`), `]}`) + `],"nextCursor":"more"}`
	pages := []string{full, overlap}
	listed := 0
	c := connectHTTPScripted(t, modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		page := pages[min(listed, len(pages)-1)]
		listed++
		return resultResponse(request, page), nil
	}))

	for range pages {
		_, err := c.ListToolsByPage(t.Context(), mcp.ListToolsRequest{})
		require.NoError(t, err)
	}
	require.LessOrEqual(t, knownToolCount(c), maxKnownTools, "the cap holds")
	assert.Equal(t, maxKnownTools, knownToolCount(c), "only as many entries go as the page needs")
	for _, prefix := range []string{"a", "b"} {
		for i := range 1000 {
			if !knows(c, fmt.Sprintf("%s%d", prefix, i)) {
				t.Fatalf("%s%d from the page is not known", prefix, i)
			}
		}
	}
	countedToolBytes(t, c)
}

// A tool with no header bindings changes no header, so the cache keeps
// nothing of it, and a tool listed again without bindings loses the ones it
// had.
func TestAToolWithoutHeaderBindingsIsNotKept(t *testing.T) {
	plain := func(name string) string { return `{"name":"` + name + `","inputSchema":{"type":"object"}}` }
	pages := []string{
		`{"tools":[` + boundTool("a") + `,` + plain("b") + `]}`,
		`{"tools":[` + plain("a") + `]}`,
	}
	listed := 0
	c := connectHTTPScripted(t, modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		page := pages[min(listed, len(pages)-1)]
		listed++
		return resultResponse(request, page), nil
	}))

	_, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	assert.True(t, knows(c, "a"), "a binds a header")
	assert.False(t, knows(c, "b"), "b binds none")
	assert.Equal(t, 1, knownToolCount(c))

	_, err = c.ListToolsByPage(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	assert.False(t, knows(c, "a"), "a listed again without bindings keeps none")
	assert.Zero(t, knownToolCount(c))
	assert.Zero(t, countedToolBytes(t, c))
}

// A name a page repeats counts once towards the cap, and its bytes count
// once towards the byte budget.
func TestRepeatedNamesCountOnceTowardsTheCap(t *testing.T) {
	page := `{"tools":[` + boundTool("dup") + `,` + boundTool("dup") + `,` +
		strings.TrimPrefix(toolPage("t", maxKnownTools+8, ""), `{"tools":[`)
	c := connectHTTPScripted(t, modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		return resultResponse(request, page), nil
	}))

	_, err := c.ListToolsByPage(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	assert.Equal(t, maxKnownTools, knownToolCount(c))
	assert.True(t, knows(c, "dup"))
	assert.True(t, knows(c, fmt.Sprintf("t%d", maxKnownTools-2)), "the last distinct name within the cap is known")
	assert.False(t, knows(c, fmt.Sprintf("t%d", maxKnownTools-1)), "the first distinct name past the cap is not known")

	// The repeated tool has the longest name, so no later tool is larger:
	// the page fits only when the repeat counts once.
	dup := deepTool("dupdupdup", 300, 1)
	dupBytes := toolBytes("dupdupdup", definedBindings(t, dup))
	definitions, used, last := []string{dup, dup}, dupBytes, ""
	for i := 1; ; i++ {
		name := fmt.Sprintf("w%d", i)
		definition := deepTool(name, 300, 1)
		n := toolBytes(name, definedBindings(t, definition))
		if used+n > maxKnownToolBytes {
			break
		}
		definitions, used, last = append(definitions, definition), used+n, name
	}
	require.Greater(t, used+dupBytes, maxKnownToolBytes, "counting the repeat twice would not fit")
	bytePage := `{"tools":[` + strings.Join(definitions, ",") + `]}`
	c = connectHTTPScripted(t, modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		return resultResponse(request, bytePage), nil
	}))

	_, err = c.ListToolsByPage(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	assert.True(t, knows(c, last), "%s fits only when the repeated name counts once", last)
	assert.Equal(t, used, countedToolBytes(t, c))
}

// A server also picks how many bindings each tool has and how long they
// are: paging through tools that fill the budget in a few keeps the cache
// within it, and the page just listed is known.
func TestPagingPastTheByteBudgetKeepsTheToolCacheWithinIt(t *testing.T) {
	const depth, pages = 300, 14
	listed := 0
	c := connectHTTPScripted(t, modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		listed++
		return resultResponse(request, `{"tools":[`+deepTool(fmt.Sprintf("deep%d", listed), depth, 1)+`],"nextCursor":"more"}`), nil
	}))

	for range pages {
		_, err := c.ListToolsByPage(t.Context(), mcp.ListToolsRequest{})
		require.NoError(t, err)
		require.LessOrEqual(t, heldToolBytes(c), maxKnownToolBytes, "the cache passed the byte budget after page %d", listed)
		require.LessOrEqual(t, countedToolBytes(t, c), maxKnownToolBytes, "the count passed the byte budget after page %d", listed)
	}
	last := fmt.Sprintf("deep%d", pages)
	require.True(t, knows(c, last), "the page just listed is known")
	bindings, _ := c.toolNamed(last)
	require.Len(t, bindings, depth)
	assert.Greater(t, countedToolBytes(t, c)+toolBytes(last, bindings), maxKnownToolBytes,
		"only as many entries go as the page needs")
}

// A single page, or a whole listing, past the byte budget keeps its first
// tools that fit; the tools after them are no smaller, so none is kept.
func TestAListingPastTheByteBudgetKeepsItsFirstTools(t *testing.T) {
	const depth, tools, half = 300, 12, 6
	definitions := make([]string, tools)
	for i := range definitions {
		definitions[i] = deepTool(fmt.Sprintf("w%02d", i), depth, 1)
	}
	listings := map[string]struct {
		pages map[string]string
		list  func(*Client) error
	}{
		"one page": {
			pages: map[string]string{"": `{"tools":[` + strings.Join(definitions, ",") + `]}`},
			list: func(c *Client) error {
				_, err := c.ListToolsByPage(t.Context(), mcp.ListToolsRequest{})
				return err
			},
		},
		"a whole listing": {
			pages: map[string]string{
				"":   `{"tools":[` + strings.Join(definitions[:half], ",") + `],"nextCursor":"p2"}`,
				"p2": `{"tools":[` + strings.Join(definitions[half:], ",") + `]}`,
			},
			list: func(c *Client) error {
				_, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
				return err
			},
		},
	}
	for name, listing := range listings {
		t.Run(name, func(t *testing.T) {
			c := connectHTTPScripted(t, pagedListingScript(listing.pages))
			require.NoError(t, listing.list(c))

			require.LessOrEqual(t, heldToolBytes(c), maxKnownToolBytes, "the cache holds more than the byte budget")
			kept := 0
			for kept < tools && knows(c, fmt.Sprintf("w%02d", kept)) {
				kept++
			}
			require.Positive(t, kept, "the first tool is known")
			require.Less(t, kept, tools)
			assert.Equal(t, kept, knownToolCount(c), "no tool after the first that does not fit is known")
			assert.Greater(t, countedToolBytes(t, c)+toolBytes(fmt.Sprintf("w%02d", kept), definedBindings(t, definitions[kept])), maxKnownToolBytes,
				"the first tool not kept would not fit")
		})
	}
}

// A tool that cannot fit in what is left of the byte budget is not kept,
// and the tools after it that fit still are.
func TestAToolThatCannotFitIsSkipped(t *testing.T) {
	huge := deepTool("huge", 600, 40)
	require.Greater(t, toolBytes("huge", definedBindings(t, huge)), maxKnownToolBytes, "huge cannot fit alone")
	big := func(name string) string { return deepTool(name, 420, 40) }
	bigBytes := toolBytes("big1", definedBindings(t, big("big1")))
	require.Less(t, bigBytes, maxKnownToolBytes)
	require.Greater(t, 2*bigBytes, maxKnownToolBytes, "two big tools do not fit together")

	tests := []struct {
		name      string
		listings  []string
		known     []string
		notKnown  []string
		lastPaged bool
	}{
		{
			name:     "a tool past the budget alone, in a whole listing",
			listings: []string{`{"tools":[` + huge + `,` + boundTool("a") + `,` + boundTool("b") + `]}`},
			known:    []string{"a", "b"},
			notKnown: []string{"huge"},
		},
		{
			name: "a tool past the budget alone, on a page over a kept cache",
			listings: []string{
				`{"tools":[` + boundTool("x") + `,` + boundTool("y") + `]}`,
				`{"tools":[` + huge + `,` + boundTool("y") + `]}`,
			},
			known:     []string{"x", "y"},
			notKnown:  []string{"huge"},
			lastPaged: true,
		},
		{
			name:     "a tool past what is left of the budget",
			listings: []string{`{"tools":[` + big("big1") + `,` + big("big2") + `,` + boundTool("small") + `]}`},
			known:    []string{"big1", "small"},
			notKnown: []string{"big2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listed := 0
			c := connectHTTPScripted(t, modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
				page := tt.listings[min(listed, len(tt.listings)-1)]
				listed++
				return resultResponse(request, page), nil
			}))
			for i := range tt.listings {
				var err error
				if tt.lastPaged && i == len(tt.listings)-1 {
					_, err = c.ListToolsByPage(t.Context(), mcp.ListToolsRequest{})
				} else {
					_, err = c.ListTools(t.Context(), mcp.ListToolsRequest{})
				}
				require.NoError(t, err)
			}
			for _, name := range tt.known {
				assert.True(t, knows(c, name), "%s fits and is kept", name)
			}
			for _, name := range tt.notKnown {
				assert.False(t, knows(c, name), "%s cannot fit", name)
			}
			assert.Equal(t, len(tt.known), knownToolCount(c))
			countedToolBytes(t, c)
		})
	}
}

// A listing that fills the byte budget exactly keeps every tool, and a page
// relisting one of them drops nothing to make room.
func TestAListingThatFillsTheByteBudgetKeepsItAll(t *testing.T) {
	const depth, deep = 300, 10
	definitions := make([]string, 0, deep+1)
	size := 0
	for i := range deep {
		name := fmt.Sprintf("w%d", i)
		definitions = append(definitions, deepTool(name, depth, 1))
		size += toolBytes(name, definedBindings(t, definitions[i]))
	}
	require.Less(t, size, maxKnownToolBytes)
	// The last tool takes the rest of the budget: one binding whose property
	// name is as long as the rest needs.
	propLen := maxKnownToolBytes - size - toolBytes("fill", []mcp.ParamHeaderBinding{{Path: []string{""}, Header: "Fill"}})
	require.Positive(t, propLen)
	fill := `{"name":"fill","inputSchema":{"type":"object","properties":{"` + strings.Repeat("f", propLen) + `":{"type":"string","x-mcp-header":"Fill"}}}}`
	require.Equal(t, maxKnownToolBytes-size, toolBytes("fill", definedBindings(t, fill)))
	definitions = append(definitions, fill)

	pages := []string{`{"tools":[` + strings.Join(definitions, ",") + `]}`, `{"tools":[` + fill + `]}`}
	listed := 0
	c := connectHTTPScripted(t, modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		page := pages[min(listed, len(pages)-1)]
		listed++
		return resultResponse(request, page), nil
	}))

	_, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	assert.Equal(t, deep+1, knownToolCount(c), "a listing that fills the budget exactly keeps every tool")
	assert.Equal(t, maxKnownToolBytes, countedToolBytes(t, c))

	_, err = c.ListToolsByPage(t.Context(), mcp.ListToolsRequest{})
	require.NoError(t, err)
	assert.Equal(t, deep+1, knownToolCount(c), "relisting a kept tool drops nothing")
	assert.Equal(t, maxKnownToolBytes, countedToolBytes(t, c))
}

// A complete listing over a cache that already holds tools makes the byte
// count the new list's, not the sum of both.
func TestACompleteListingOverAKeptCacheKeepsTheByteCount(t *testing.T) {
	c := connectHTTPScripted(t, listingScript([]string{"a", "b"}, []string{"b", "c"}))
	for range 3 {
		_, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
		require.NoError(t, err)
		assert.Equal(t, 2, knownToolCount(c))
		countedToolBytes(t, c)
	}
}

// toolBytes counts what a binding takes in memory: the binding itself and
// each path element's string header, beside the bytes they point to, so
// that many short bindings count for what they hold.
func TestToolBytesCountsWhatEachBindingTakes(t *testing.T) {
	bindings := []mcp.ParamHeaderBinding{{Path: []string{"a", "bc"}, Header: "H"}}
	want := len("t") + int(unsafe.Sizeof(mcp.ParamHeaderBinding{})) + len("H") + 2*int(unsafe.Sizeof("")) + len("a") + len("bc")
	assert.Equal(t, want, toolBytes("t", bindings))
}

// toolBytes stops counting past the byte budget, at maxKnownToolBytes+1, so
// that no sum of counts wraps on a 32-bit build however large a tool is; up
// to the budget it counts exactly.
func TestToolBytesStopsPastTheBudget(t *testing.T) {
	long := strings.Repeat("h", maxKnownToolBytes)
	past := []mcp.ParamHeaderBinding{{Path: []string{"a"}, Header: long}, {Path: []string{"b"}, Header: long}, {Path: []string{"c"}, Header: long}}
	assert.Equal(t, maxKnownToolBytes+1, toolBytes("t", past))
	assert.Equal(t, maxKnownToolBytes+1, toolBytes("t", past[:1]))
	assert.Equal(t, maxKnownToolBytes+1, toolBytes(long, past[:1]), "a name past the budget")
	assert.Equal(t, maxKnownToolBytes+1, toolBytes("t", []mcp.ParamHeaderBinding{{Path: []string{long}, Header: "h"}}), "a path element past the budget")

	frame := len("t") + int(unsafe.Sizeof(mcp.ParamHeaderBinding{})) + int(unsafe.Sizeof("")) + len("a")
	at := []mcp.ParamHeaderBinding{{Path: []string{"a"}, Header: long[:maxKnownToolBytes-frame]}}
	assert.Equal(t, maxKnownToolBytes, toolBytes("t", at), "a tool at the budget counts exactly")
}

// Random sequences of merges, replaces and forgets over tools of every
// shape keep the byte count the sum over the cache, within both bounds, with
// every page kept as a model of the rules keeps it and nothing evicted that
// a page did not need.
func TestRandomListingsKeepTheByteCount(t *testing.T) {
	const names, operations = 80, 120
	var definitions []string
	for i := range names {
		name := fmt.Sprintf("x%d", i)
		// Long nesting names fill the budget with few path elements, which
		// keeps the walks of each check short.
		definitions = append(definitions, `{"name":"`+name+`","inputSchema":{"type":"object"}}`, boundTool(name),
			deepTool(name, 10+i%30, 200+i%800), deepTool(name, 30, 1000))
	}
	definitions = append(definitions, deepTool("huge", 130, 1000))
	var decoded struct {
		Tools []mcp.Tool `json:"tools"`
	}
	require.NoError(t, json.Unmarshal([]byte(`{"tools":[`+strings.Join(definitions, ",")+`]}`), &decoded))
	pool, huge := decoded.Tools, len(decoded.Tools)-1
	// poolBytes is what each tool of the pool counts, 0 for one without
	// bindings.
	poolBytes := make([]int, len(pool))
	for i := range pool {
		if bindings := mcp.ExtractParamHeaderBindings(&pool[i]); len(bindings) > 0 {
			poolBytes[i] = toolBytes(pool[i].Name, bindings)
		}
	}
	require.Greater(t, poolBytes[huge], maxKnownToolBytes, "huge cannot fit alone")
	// keep is the model of what a listing keeps, by name: the last listing
	// of a name only, an earlier one taking no room, bound tools only, up to
	// the cap, skipping what does not fit.
	keep := func(picks []int) map[string]int {
		last := map[string]int{}
		for at, i := range picks {
			last[pool[i].Name] = at
		}
		kept, size := map[string]int{}, 0
		for at, i := range picks {
			name, n := pool[i].Name, poolBytes[i]
			switch {
			case last[name] != at:
				continue
			case len(kept) >= maxKnownTools:
				return kept
			case n == 0, size+n > maxKnownToolBytes:
				continue
			}
			kept[name], size = n, size+n
		}
		return kept
	}
	snapshot := func(c *Client) map[string]int {
		c.toolsMu.RLock()
		defer c.toolsMu.RUnlock()
		out := make(map[string]int, len(c.knownTools))
		for name, bindings := range c.knownTools {
			out[name] = toolBytes(name, bindings)
		}
		return out
	}
	pastBound, skipped := 0, 0
	for _, seed := range []uint64{1, 2} {
		r := rand.New(rand.NewPCG(seed, seed*7+1))
		list := func(n int) ([]int, []mcp.Tool) {
			picks := make([]int, 0, n)
			for range n {
				switch {
				case len(picks) > 0 && r.IntN(10) == 0:
					picks = append(picks, picks[r.IntN(len(picks))])
				case r.IntN(100) == 0:
					picks = append(picks, huge)
				default:
					picks = append(picks, r.IntN(huge))
				}
			}
			tools := make([]mcp.Tool, len(picks))
			for i, pick := range picks {
				tools[i] = pool[pick]
			}
			return picks, tools
		}
		c := connectHTTPScripted(t, modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
			return resultResponse(request, `{"tools":[]}`), nil
		}))
		for op := range operations {
			before := snapshot(c)
			switch k := r.IntN(100); {
			case k < 70:
				picks, page := list(1 + r.IntN(12))
				want := keep(picks)
				c.rememberTools(page)
				after := snapshot(c)
				onPage, wantBytes := map[string]bool{}, 0
				for _, tool := range page {
					onPage[tool.Name] = true
					if _, kept := want[tool.Name]; !kept {
						_, known := after[tool.Name]
						require.False(t, known, "seed %d op %d: %s is on the page and not kept, yet known", seed, op, tool.Name)
					}
				}
				for _, pick := range picks {
					if _, kept := want[pool[pick].Name]; !kept && poolBytes[pick] > 0 {
						skipped++
					}
				}
				for name, n := range want {
					wantBytes += n
					require.Equal(t, n, after[name], "seed %d op %d: %s is not kept as the page lists it", seed, op, name)
				}
				rest, restBytes, evicted, evictedBytes, largest := 0, 0, 0, 0, 0
				for name, n := range before {
					if onPage[name] {
						continue
					}
					rest, restBytes = rest+1, restBytes+n
					if _, ok := after[name]; !ok {
						evicted, evictedBytes, largest = evicted+1, evictedBytes+n, max(largest, n)
					}
				}
				needCount, needBytes := rest+len(want)-maxKnownTools, restBytes+wantBytes-maxKnownToolBytes
				if needCount <= 0 && needBytes <= 0 {
					require.Zero(t, evicted, "seed %d op %d: entries evicted though the page fits", seed, op)
				} else {
					pastBound++
					require.False(t, evicted > 0 && evicted-1 >= needCount && evictedBytes-largest >= needBytes,
						"seed %d op %d: evicted past the point where both bounds hold", seed, op)
				}
			case k < 80:
				picks, listing := list(r.IntN(40))
				c.replaceTools(listing)
				require.Equal(t, keep(picks), snapshot(c), "seed %d op %d: the replace keeps what the listing keeps", seed, op)
			default:
				name := fmt.Sprintf("x%d", r.IntN(names))
				c.forgetTool(name)
				require.NotContains(t, snapshot(c), name, "seed %d op %d", seed, op)
			}
			counted := countedToolBytes(t, c)
			require.LessOrEqual(t, counted, maxKnownToolBytes, "seed %d op %d", seed, op)
			require.LessOrEqual(t, knownToolCount(c), maxKnownTools, "seed %d op %d", seed, op)
		}
	}
	t.Logf("merges past a bound: %d; bound tools a page did not keep: %d", pastBound, skipped)
}
