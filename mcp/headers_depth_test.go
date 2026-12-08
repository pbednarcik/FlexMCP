package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deepHeaderSchema is a chain depth deep: at each level a property named
// with 64 bytes nests the next, beside a string property, and the deepest
// level holds one header-bound leaf.
func deepHeaderSchema(depth int) json.RawMessage {
	level := `,"properties":{"s":{"type":"string"},"` + strings.Repeat("n", 64) + `":{"type":"object"`
	var b strings.Builder
	b.WriteString(`{"type":"object"`)
	for range depth {
		b.WriteString(level)
	}
	b.WriteString(`,"properties":{"leaf":{"type":"string","x-mcp-header":"Leaf"}}`)
	b.WriteString(strings.Repeat(`}}`, depth))
	b.WriteString(`}`)
	return json.RawMessage(b.String())
}

// allocatedBytes is the fewest bytes f allocated in three runs, after one to
// warm up.
func allocatedBytes(f func()) uint64 {
	f()
	fewest := uint64(math.MaxUint64)
	for range 3 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		fewest = min(fewest, after.TotalAlloc-before.TotalAlloc)
	}
	return fewest
}

// Checking and binding a tool's x-mcp-header annotations allocates in
// proportion to its schema, however deep it nests: a client does both for
// every tool a server lists, so a schema twice as deep costs about twice as
// much, not four times.
func TestParamHeaderSchemaWalksAllocateLinearlyInDepth(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	const depth = 400
	shallow := &Tool{Name: "t", RawInputSchema: deepHeaderSchema(depth)}
	deep := &Tool{Name: "t", RawInputSchema: deepHeaderSchema(2 * depth)}
	require.NoError(t, ValidateParamHeaderAnnotations(deep))
	bindings := ExtractParamHeaderBindings(deep)
	require.Len(t, bindings, 1)
	require.Len(t, bindings[0].Path, 2*depth+1)
	for _, walk := range []struct {
		name string
		run  func(*Tool)
	}{
		{"validation", func(tool *Tool) { _ = ValidateParamHeaderAnnotations(tool) }},
		{"extraction", func(tool *Tool) { _ = ExtractParamHeaderBindings(tool) }},
	} {
		once := allocatedBytes(func() { walk.run(shallow) })
		twice := allocatedBytes(func() { walk.run(deep) })
		t.Logf("%s: %d bytes at depth %d, %d at depth %d", walk.name, once, depth, twice, 2*depth)
		assert.Less(t, float64(twice), 2.5*float64(once),
			"%s: %d bytes at depth %d, %d at depth %d", walk.name, once, depth, twice, 2*depth)
	}
}

// The reference walks below build every property's path whole, the plain
// way; the walks that share a path prefix must agree with them.

func referenceParamHeaderBindings(tool *Tool) []ParamHeaderBinding {
	schema, err := inputSchemaJSON(tool)
	if err != nil || !mayHoldParamHeader(schema) {
		return nil
	}
	_, props, err := schemaHeaderProperties(schema)
	tolerated := errors.Is(err, errBooleanSubschema)
	if (err != nil && !tolerated) || len(props) == 0 {
		return nil
	}
	bindings := referenceCollectBindings(props, nil, nil, tolerated)
	if tolerated {
		bindings = withoutSharedHeaderNames(bindings)
	}
	if len(bindings) == 0 {
		return nil
	}
	return bindings
}

// withoutSharedHeaderNames drops every binding whose header name another
// binding shares, compared case-insensitively as header names are.
func withoutSharedHeaderNames(bindings []ParamHeaderBinding) []ParamHeaderBinding {
	if len(bindings) < 2 {
		return bindings
	}
	count := make(map[string]int, len(bindings))
	for _, binding := range bindings {
		count[strings.ToLower(binding.Header)]++
	}
	return slices.DeleteFunc(bindings, func(binding ParamHeaderBinding) bool {
		return count[strings.ToLower(binding.Header)] > 1
	})
}

func referenceCollectBindings(props map[string]headerSchemaProperty, prefix []string, out []ParamHeaderBinding, tolerated bool) []ParamHeaderBinding {
	for name, prop := range props {
		path := make([]string, len(prefix)+1)
		copy(path, prefix)
		path[len(prefix)] = name

		var header string
		if json.Unmarshal(prop.XMCPHeader, &header) == nil && header != "" &&
			(!tolerated || prop.isHeaderPrimitive() && validateHeaderToken(header) == nil) {
			out = append(out, ParamHeaderBinding{Path: path, Header: header})
		}
		if len(prop.Properties) > 0 {
			out = referenceCollectBindings(prop.Properties, path, out, tolerated)
		}
	}
	return out
}

func referenceValidateAnnotations(tool *Tool) error {
	data, err := inputSchemaJSON(tool)
	if err != nil || !mayHoldParamHeader(data) {
		return nil
	}
	schema, props, err := schemaHeaderProperties(data)
	if err != nil {
		return nil
	}
	var dialect schemaDialect
	if root, ok := schema.(map[string]any); ok {
		dialect = schemaDialectOf(root["$schema"])
	}
	if at := referenceMisplacedParamHeader(schema, dialect, "#", true, false); at != "" {
		return fmt.Errorf("x-mcp-header at %s: only a property reached from the root through properties alone may carry it", at)
	}
	if len(props) == 0 {
		return nil
	}
	return referenceValidateIn(props, "", make(map[string]bool))
}

func referenceMisplacedParamHeader(schema any, dialect schemaDialect, path string, chain, property bool) string {
	switch v := schema.(type) {
	case map[string]any:
		if _, ok := v["x-mcp-header"]; ok && (!chain || !property) {
			return path
		}
		_, dialect = embeddedResource(v, dialect)
		for _, key := range slices.Sorted(maps.Keys(v)) {
			child := v[key]
			switch kind := subschemaKeyword(key, dialect); {
			case key == "properties":
				if properties, ok := child.(map[string]any); ok {
					for _, name := range slices.Sorted(maps.Keys(properties)) {
						if at := referenceMisplacedParamHeader(properties[name], dialect, path+"/properties/"+name, chain, true); at != "" {
							return at
						}
					}
				}
			case kind == namedSubschemas:
				if schemas, ok := child.(map[string]any); ok {
					for _, name := range slices.Sorted(maps.Keys(schemas)) {
						if at := referenceMisplacedParamHeader(schemas[name], dialect, path+"/"+key+"/"+name, false, false); at != "" {
							return at
						}
					}
				}
			case kind == subschemas:
				if at := referenceMisplacedParamHeader(child, dialect, path+"/"+key, false, false); at != "" {
					return at
				}
			}
		}
	case []any:
		for i, child := range v {
			if at := referenceMisplacedParamHeader(child, dialect, path+"/"+strconv.Itoa(i), false, false); at != "" {
				return at
			}
		}
	}
	return ""
}

func referenceValidateIn(props map[string]headerSchemaProperty, prefix string, seen map[string]bool) error {
	for name, prop := range props {
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		if prop.XMCPHeader != nil {
			if !prop.isHeaderPrimitive() {
				return fmt.Errorf(
					"property %q: x-mcp-header can only be applied to primitive types (integer, string, boolean), got %s",
					path, describeSchemaType(prop))
			}
			var header string
			if err := json.Unmarshal(prop.XMCPHeader, &header); err != nil || header == "" {
				return fmt.Errorf("property %q: x-mcp-header must be a non-empty string", path)
			}
			if err := validateHeaderToken(header); err != nil {
				return fmt.Errorf("property %q: %w", path, err)
			}
			lower := strings.ToLower(header)
			if seen[lower] {
				return fmt.Errorf("property %q: duplicate x-mcp-header value %q (case-insensitive)", path, header)
			}
			seen[lower] = true
		}
		if len(prop.Properties) > 0 {
			if err := referenceValidateIn(prop.Properties, path, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

// headerWalkCorpus is the schemas of the x-mcp-header tests, and nested, wide
// and oddly named ones: empty names before each error a property can have,
// names holding dots and slashes, bindings under a binding, and annotations
// misplaced deep under other keywords or after a sibling keyword's schemas.
func headerWalkCorpus() map[string]string {
	const (
		draft04 = `"$schema":"http://json-schema.org/draft-04/schema#",`
		draft06 = `"$schema":"http://json-schema.org/draft-06/schema#",`
		draft07 = `"$schema":"http://json-schema.org/draft-07/schema#",`
	)
	escaped := "x-mcp-\\" + "u0068eader"
	region := `"region":{"type":"string","x-mcp-header":"Region"}`
	zone := `"zone":{"type":"string","x-mcp-header":"Zone"}`
	corpus := map[string]string{
		"header tool":                    string(headerTool().RawInputSchema),
		"valid":                          `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"A"}}}`,
		"non-primitive":                  `{"type":"object","properties":{"a":{"type":"array","x-mcp-header":"A"}}}`,
		"empty header":                   `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":""}}}`,
		"header not a string":            `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":7}}}`,
		"invalid token":                  `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"bad header"}}}`,
		"duplicates":                     `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"Dup"},"b":{"type":"string","x-mcp-header":"dup"}}}`,
		"duplicates across levels":       `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"Dup"},"nested":{"type":"object","properties":{"b":{"type":"string","x-mcp-header":"Dup"}}}}}`,
		"type arrays":                    `{"type":"object","properties":{"note":{"type":["string","null"]},"region":{"type":"string","x-mcp-header":"Region"}}}`,
		"nullable union":                 `{"type":"object","properties":{"region":{"type":["string","null"],"x-mcp-header":"Region"}}}`,
		"no declared type":               `{"type":"object","properties":{"o":{"type":"object","properties":{"a":{"x-mcp-header":"A"}}}}}`,
		"type unreadable":                `{"type":"object","properties":{"o":{"type":"object","properties":{"a":{"type":7,"x-mcp-header":"A"}}}}}`,
		"unreadable":                     `{"type": "object", "properties": {`,
		"escaped key on an array":        `{"type":"object","properties":{"a":{"type":"array","` + escaped + `":"A"}}}`,
		"escaped key under items":        `{"type":"object","items":{"` + escaped + `":"A"}}`,
		"escaped key, schema unread":     `{"properties":{"a":{"` + escaped + `":"A"`,
		"escaped key binds":              `{"type":"object","properties":{"a":{"type":"string","` + escaped + `":"A"}}}`,
		"upper-case key":                 `{"type":"object","properties":{"a":{"type":"array","X-MCP-HEADER":""}}}`,
		"key under Properties":           `{"type":"object","Properties":{"a":{"type":"string","x-mcp-header":"A"}}}`,
		"key beside a Type":              `{"type":"object","properties":{"a":{"Type":"string","x-mcp-header":"A"}}}`,
		"key under a nested PROPERTIES":  `{"type":"object","properties":{"b":{"type":"object","PROPERTIES":{"c":{"type":"string","x-mcp-header":"C"}}}}}`,
		"exact key beside another case":  `{"type":"object","properties":{"a":{"type":"string","X-MCP-HEADER":"B","x-mcp-header":"A"}}}`,
		"trailing data":                  `{"type":"object","properties":{"a":{"type":"array","x-mcp-header":"A"}}} {}`,
		"a boolean property":             `{"type":"object","properties":{"b":true,"a":{"type":"array","x-mcp-header":"A"}}}`,
		"properties not an object":       `{"type":"object","properties":{"a":{"type":"array","x-mcp-header":"A"},"b":{"type":"object","properties":[]}}}`,
		"a true property":                `{"type":"object","properties":{` + region + `,"extra":true}}`,
		"a boolean property nested":      `{"type":"object","properties":{` + region + `,"o":{"type":"object","properties":{"b":true}}}}`,
		"a boolean beside a nested one":  `{"type":"object","properties":{"o":{"type":"object","properties":{"b":true,` + region + `}}}}`,
		"a boolean under another key":    `{"type":"object","properties":{` + region + `,"list":{"type":"array","items":false}}}`,
		"tolerated alone":                `{"type":"object","properties":{"b":true,"a":{"type":"array","x-mcp-header":"A"},` + region + `}}`,
		"tolerated, alike in case":       `{"type":"object","properties":{"extra":true,` + zone + `,"a":{"type":"string","x-mcp-header":"Region"},"b":{"type":"string","x-mcp-header":"region"}}}`,
		"tolerated, alike, one nested":   `{"type":"object","properties":{"extra":true,` + zone + `,"a":{"type":"string","x-mcp-header":"Region"},"o":{"type":"object","properties":{"b":{"type":"string","x-mcp-header":"REGION"}}}}}`,
		"tolerated, a space":             `{"type":"object","properties":{"extra":true,` + zone + `,"a":{"type":"string","x-mcp-header":"Re gion"}}}`,
		"tolerated, non-ASCII":           `{"type":"object","properties":{"extra":true,` + zone + `,"a":{"type":"string","x-mcp-header":"Régión"}}}`,
		"under allOf":                    `{"type":"object","allOf":[{"properties":{"x":{"type":"string","x-mcp-header":"X"}}}]}`,
		"under not":                      `{"type":"object","not":{"properties":{"x":{"type":"string","x-mcp-header":"X"}}}}`,
		"under $defs":                    `{"type":"object","$defs":{"d":{"properties":{"x":{"type":"string","x-mcp-header":"X"}}}}}`,
		"under definitions":              `{"type":"object","definitions":{"d":{"properties":{"x":{"type":"string","x-mcp-header":"X"}}}}}`,
		"under items":                    `{"type":"object","properties":{"list":{"type":"array","items":{"type":"string","x-mcp-header":"X"}}}}`,
		"nested beside const data":       `{"type":"object","properties":{"o":{"type":"object","properties":{"x":{"type":"string","x-mcp-header":"X"}}}},"const":{"x-mcp-header":"data"}}`,
		"draft-07 dependencies":          `{` + draft07 + `"type":"object","dependencies":{"const":{"properties":{"x":{"type":"string","x-mcp-header":"X"}}}}}`,
		"dependentRequired data":         `{"type":"object","dependentRequired":{"x-mcp-header":["y"]}}`,
		"extension data":                 `{"type":"object","extension-data":{"x-mcp-header":"data"}}`,
		"beside a huge number":           `{"type":"object","x-big":1e400,"allOf":[{"properties":{"x":{"type":"string","x-mcp-header":"X"}}}]}`,
		"draft-04 contains is data":      `{` + draft04 + `"type":"object","contains":{"x-mcp-header":"data"}}`,
		"draft-06 contains is a schema":  `{` + draft06 + `"type":"object","contains":{"x-mcp-header":"X"}}`,
		"a 2020-12 resource in draft-07": `{` + draft07 + `"type":"object","allOf":[{"$id":"urn:child","$schema":"https://json-schema.org/draft/2020-12/schema","prefixItems":[{"x-mcp-header":"X"}]}]}`,
		"a draft-07 resource in 2020-12": `{"type":"object","allOf":[{"$id":"urn:child",` + draft07 + `"prefixItems":[{"x-mcp-header":"data"}]}]}`,
		"on the root":                    `{"type":"string","x-mcp-header":"Root"}`,
		"empty names":                    `{"type":"object","properties":{"":{"type":"object","properties":{"":{"type":"object","properties":{"x":{"type":"string","x-mcp-header":"X"}}},"y":{"type":"string","x-mcp-header":"Y"}}}}}`,
		"an empty name, then an error":   `{"type":"object","properties":{"":{"type":"object","properties":{"":{"type":"object","properties":{"x":{"type":"array","x-mcp-header":"X"}}}}}}}`,
		"an empty name mid-path":         `{"type":"object","properties":{"a":{"type":"object","properties":{"":{"type":"object","properties":{"b":{"type":"string","x-mcp-header":"bad header"}}}}}}}`,
		"an empty name, an empty header": `{"type":"object","properties":{"":{"type":"string","x-mcp-header":""}}}`,
		"an empty name misplaced":        `{"type":"object","properties":{"":{"type":"object","items":{"properties":{"":{"x-mcp-header":"X"}}}}}}`,
		"names with dots and slashes":    `{"type":"object","properties":{"a.b":{"type":"object","properties":{"c/d":{"type":"object","properties":{"~e":{"type":"integer","x-mcp-header":"bad:header"}}}}}}}`,
		"slashes misplaced":              `{"type":"object","properties":{"a/b":{"type":"object","properties":{"c.d":{"type":"array","prefixItems":[{},{},{},{},{},{},{},{},{},{},{},{"x-mcp-header":"X"}]}}}}}`,
		"an empty name, then no header":  `{"type":"object","properties":{"":{"type":"object","properties":{"x":{"type":"string","x-mcp-header":""}}}}}`,
		"an empty name, then a bad name": `{"type":"object","properties":{"":{"type":"object","properties":{"x":{"type":"string","x-mcp-header":"bad header"}}}}}`,
		"empty names, then a duplicate":  `{"type":"object","properties":{"":{"type":"object","properties":{"":{"type":"object","properties":{"x":{"type":"string","x-mcp-header":"Dup"}}},"y":{"type":"string","x-mcp-header":"dup"}}}}}`,
		"a binding with bindings under":  `{"type":"object","properties":{"o":{"type":"string","x-mcp-header":"O","properties":{"x":{"type":"string","x-mcp-header":"X","properties":{"y":{"type":"string","x-mcp-header":"Y"}}}}}}}`,
		"misplaced in a second $defs":    `{"type":"object","$defs":{"a":{"type":"string"},"b":{"x-mcp-header":"X"}}}`,
		"misplaced after an allOf":       `{"type":"object","allOf":[{}],"not":{"x-mcp-header":"X"}}`,
	}

	// A chain whose levels each hold a header-bound leaf beside the next.
	chain := func(depth int, leaf func(level int) string) string {
		var b strings.Builder
		b.WriteString(`{"type":"object"`)
		for level := range depth {
			fmt.Fprintf(&b, `,"properties":{%s,"next.%d":{"type":"object"`, leaf(level), level)
		}
		b.WriteString(strings.Repeat(`}}`, depth))
		b.WriteString(`}`)
		return b.String()
	}
	good := func(level int) string {
		return fmt.Sprintf(`"h":{"type":"boolean","x-mcp-header":"H%d"}`, level)
	}
	const depth = 24
	corpus["a deep chain"] = chain(depth, good)
	corpus["a deep chain, a bad header deep"] = chain(depth, func(level int) string {
		if level == 17 {
			return `"h":{"type":"string","x-mcp-header":"bad header"}`
		}
		return good(level)
	})
	corpus["a deep chain, a non-primitive deep"] = chain(depth, func(level int) string {
		if level == 12 {
			return `"h":{"type":["string","object"],"x-mcp-header":"H12"}`
		}
		return good(level)
	})
	corpus["a deep chain, a duplicate deep"] = chain(depth, func(level int) string {
		if level == depth-1 {
			return `"h":{"type":"integer","x-mcp-header":"h0"}`
		}
		return good(level)
	})
	corpus["a deep chain, tolerated"] = chain(depth, func(level int) string {
		switch level {
		case 8:
			return `"b":false,` + good(level)
		case 14:
			return `"h":{"type":"string","x-mcp-header":"bad header"}`
		case 19:
			return `"h":{"type":"string","x-mcp-header":"H5"}`
		}
		return good(level)
	})
	corpus["a deep chain, misplaced deep"] = chain(depth, func(level int) string {
		if level == 20 {
			return `"h":{"type":"array","items":{"allOf":[{"x-mcp-header":"X"}]}}`
		}
		return good(level)
	})

	// A wide schema, at the root and one level down.
	var wide strings.Builder
	wide.WriteString(`{"type":"object","properties":{`)
	for i := range 40 {
		fmt.Fprintf(&wide, `"p%d":{"type":"string","x-mcp-header":"P%d"},`, i, i)
	}
	wide.WriteString(`"o":{"type":"object","properties":{`)
	for i := range 40 {
		if i > 0 {
			wide.WriteByte(',')
		}
		fmt.Fprintf(&wide, `"q%d":{"type":"object","properties":{"r":{"type":"integer","x-mcp-header":"Q%d"}}}`, i, i)
	}
	wide.WriteString(`}}}}`)
	corpus["a wide schema"] = wide.String()
	return corpus
}

// errorText is err's text, or "<nil>".
func errorText(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}

// sortedBindings is bindings rendered one per line, sorted.
func sortedBindings(bindings []ParamHeaderBinding) []string {
	if bindings == nil {
		return nil
	}
	lines := make([]string, len(bindings))
	for i, binding := range bindings {
		lines[i] = strconv.Quote(binding.Header) + " " + fmt.Sprintf("%q", binding.Path)
	}
	slices.Sort(lines)
	return lines
}

// commonPrefix is the number of names a and b start with alike.
func commonPrefix(a, b []string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// requireDepthFirst checks that bindings come in an order a depth-first walk
// gives them in: a property's binding before those of the properties under
// it, and the bindings under any one property together.
func requireDepthFirst(t *testing.T, bindings []ParamHeaderBinding) {
	t.Helper()
	for i := range bindings {
		shared := math.MaxInt
		for k := i + 1; k < len(bindings); k++ {
			shared = min(shared, commonPrefix(bindings[k-1].Path, bindings[k].Path))
			if commonPrefix(bindings[i].Path, bindings[k].Path) != shared {
				t.Fatalf("bindings %d and %d: the bindings between leave their common parent: %q", i, k, bindings)
			}
			if len(bindings[k].Path) < len(bindings[i].Path) && shared == len(bindings[k].Path) {
				t.Fatalf("binding %d is under binding %d but comes first: %q", i, k, bindings)
			}
		}
	}
}

// The walks that share a path prefix bind the same properties to the same
// headers, in a depth-first order, and refuse a schema with the same error,
// as the reference walks do. A walk visits a schema's properties in Go's map
// order, so each schema is walked many times, its bindings compared on the
// first walks and its errors as the sets all walks gave.
func TestParamHeaderWalksAgreeWithTheReference(t *testing.T) {
	if raceEnabled {
		t.Skip("the walks run on one goroutine: the race detector adds only time")
	}
	for name, raw := range headerWalkCorpus() {
		t.Run(name, func(t *testing.T) {
			tool := &Tool{Name: "t", RawInputSchema: json.RawMessage(raw)}
			gotErrors, wantErrors := map[string]bool{}, map[string]bool{}
			for run := range 256 {
				gotErrors[errorText(ValidateParamHeaderAnnotations(tool))] = true
				wantErrors[errorText(referenceValidateAnnotations(tool))] = true
				if run >= 32 {
					continue
				}

				got, want := ExtractParamHeaderBindings(tool), referenceParamHeaderBindings(tool)
				require.Equal(t, sortedBindings(want), sortedBindings(got))
				requireDepthFirst(t, got)
				for _, binding := range got {
					if len(binding.Path) != cap(binding.Path) {
						t.Fatalf("the path %q has room for %d names: a binding's path is a copy of its own size", binding.Path, cap(binding.Path))
					}
				}
			}
			assert.Equal(t, wantErrors, gotErrors)
		})
	}
}
