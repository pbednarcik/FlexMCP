package mcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEncodeDecodeHeaderValue(t *testing.T) {
	tests := []struct {
		name    string
		value   any
		encoded string
	}{
		{"plain ascii is used as-is", "us-east-1", "us-east-1"},
		{"integers are decimal", int64(42), "42"},
		{"booleans are lowercase", true, "true"},
		{"non-ascii is base64 wrapped", "café", "=?base64?Y2Fmw6k=?="},
		{"control characters are base64 wrapped", "a\nb", "=?base64?YQpi?="},
		{"leading whitespace is base64 wrapped", " lead", "=?base64?IGxlYWQ=?="},
		{"trailing whitespace is base64 wrapped", "trail ", "=?base64?dHJhaWwg?="},
		// A plain value that looks like the sentinel must itself be encoded,
		// so it cannot be mistaken for an already-encoded one.
		{"sentinel lookalikes are escaped", "=?base64?notreally?=", "=?base64?PT9iYXNlNjQ/bm90cmVhbGx5Pz0=?="},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoded, ok := EncodeHeaderValue(tt.value)
			require.True(t, ok)
			assert.Equal(t, tt.encoded, encoded)

			decoded, ok := DecodeHeaderValue(encoded)
			require.True(t, ok)

			expected, ok := primitiveToHeaderString(tt.value)
			require.True(t, ok)
			assert.Equal(t, expected, decoded, "encoding must round-trip")
		})
	}
}

func TestEncodeHeaderValueRejectsNonPrimitives(t *testing.T) {
	for _, value := range []any{1.5, []string{"a"}, map[string]any{}, nil} {
		_, ok := EncodeHeaderValue(value)
		assert.False(t, ok, "%v is not a permitted header value", value)
	}
}

func TestDecodeHeaderValueRejectsBadBase64(t *testing.T) {
	_, ok := DecodeHeaderValue("=?base64?not-valid-base64!?=")
	assert.False(t, ok)
}

func TestExtractHeaderName(t *testing.T) {
	tests := []struct {
		name   string
		method MCPMethod
		params string
		want   string
		ok     bool
	}{
		{"tools/call uses the tool name", MethodToolsCall, `{"name":"search"}`, "search", true},
		{"prompts/get uses the prompt name", MethodPromptsGet, `{"name":"summarize"}`, "summarize", true},
		{"resources/read uses the uri", MethodResourcesRead, `{"uri":"file:///a"}`, "file:///a", true},
		{"tasks/get uses the task id", MethodTasksGet, `{"taskId":"abc"}`, "abc", true},
		{"an absent task id is an empty name", MethodTasksCancel, `{}`, "", true},
		{"a null task id is an empty name", MethodTasksUpdate, `{"taskId":null}`, "", true},
		{"a non-string task id carries no name", MethodTasksGet, `{"taskId":5}`, "", false},
		{"other methods carry no name", MethodToolsList, `{}`, "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ExtractHeaderName(tt.method, json.RawMessage(tt.params))
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestStandardHeadersOnlyForModernVersions(t *testing.T) {
	params := json.RawMessage(`{"name":"search"}`)

	assert.Nil(t, StandardHeaders(ProtocolVersion20251125, MethodToolsCall, params),
		"earlier revisions did not define these headers")

	headers := StandardHeaders(ProtocolVersion20260728, MethodToolsCall, params)
	assert.Equal(t, string(MethodToolsCall), headers[HeaderMethod])
	assert.Equal(t, "search", headers[HeaderName])
}

func TestValidateStandardHeaders(t *testing.T) {
	callParams := json.RawMessage(`{"name":"search"}`)

	tests := []struct {
		name    string
		headers map[string]string
		version string
		method  MCPMethod
		params  json.RawMessage
		wantErr bool
	}{
		{
			name:    "earlier revisions are not checked",
			headers: nil,
			version: ProtocolVersion20251125,
			method:  MethodToolsCall,
			params:  callParams,
		},
		{
			name:    "matching headers pass",
			headers: map[string]string{HeaderMethod: "tools/call", HeaderName: "search"},
			version: ProtocolVersion20260728,
			method:  MethodToolsCall,
			params:  callParams,
		},
		{
			name:    "a base64 encoded name is decoded before comparison",
			headers: map[string]string{HeaderMethod: "tools/call", HeaderName: "=?base64?c2VhcmNo?="},
			version: ProtocolVersion20260728,
			method:  MethodToolsCall,
			params:  callParams,
		},
		{
			name:    "methods without a name need no name header",
			headers: map[string]string{HeaderMethod: "tools/list"},
			version: ProtocolVersion20260728,
			method:  MethodToolsList,
			params:  json.RawMessage(`{}`),
		},
		{
			name:    "a missing method header is rejected",
			headers: map[string]string{HeaderName: "search"},
			version: ProtocolVersion20260728,
			method:  MethodToolsCall,
			params:  callParams,
			wantErr: true,
		},
		{
			name:    "a method header disagreeing with the body is rejected",
			headers: map[string]string{HeaderMethod: "tools/list", HeaderName: "search"},
			version: ProtocolVersion20260728,
			method:  MethodToolsCall,
			params:  callParams,
			wantErr: true,
		},
		{
			name:    "a missing name header is rejected",
			headers: map[string]string{HeaderMethod: "tools/call"},
			version: ProtocolVersion20260728,
			method:  MethodToolsCall,
			params:  callParams,
			wantErr: true,
		},
		{
			name:    "a name header disagreeing with the body is rejected",
			headers: map[string]string{HeaderMethod: "tools/call", HeaderName: "other"},
			version: ProtocolVersion20260728,
			method:  MethodToolsCall,
			params:  callParams,
			wantErr: true,
		},
		{
			name:    "a task method with a matching task id passes",
			headers: map[string]string{HeaderMethod: "tasks/get", HeaderName: "abc"},
			version: ProtocolVersion20260728,
			method:  MethodTasksGet,
			params:  json.RawMessage(`{"taskId":"abc"}`),
		},
		{
			name:    "a task method without a name header is rejected",
			headers: map[string]string{HeaderMethod: "tasks/get"},
			version: ProtocolVersion20260728,
			method:  MethodTasksGet,
			params:  json.RawMessage(`{"taskId":"abc"}`),
			wantErr: true,
		},
		{
			name:    "an earlier revision's task method needs no name header",
			headers: nil,
			version: ProtocolVersion20251125,
			method:  MethodTasksGet,
			params:  json.RawMessage(`{"taskId":"abc"}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := http.Header{}
			for name, value := range tt.headers {
				header.Set(name, value)
			}

			err := ValidateStandardHeaders(header.Get, tt.version, tt.method, tt.params)
			if !tt.wantErr {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, IsHeaderMismatch(err), "want a header mismatch, got %v", err)
		})
	}
}

// headerTool is a tool whose region parameter travels in an HTTP header, and
// whose nested config.debug parameter does too.
func headerTool() *Tool {
	return &Tool{
		Name: "query",
		RawInputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"sql": { "type": "string" },
				"region": { "type": "string", "x-mcp-header": "Region" },
				"config": {
					"type": "object",
					"properties": {
						"debug": { "type": "boolean", "x-mcp-header": "Debug" }
					}
				}
			}
		}`),
	}
}

func TestExtractParamHeaderBindings(t *testing.T) {
	bindings := ExtractParamHeaderBindings(headerTool())
	require.Len(t, bindings, 2)

	byHeader := map[string][]string{}
	for _, binding := range bindings {
		byHeader[binding.Header] = binding.Path
	}
	assert.Equal(t, []string{"region"}, byHeader["Region"])
	assert.Equal(t, []string{"config", "debug"}, byHeader["Debug"], "annotations nest")
}

func TestGenerateParamHeaders(t *testing.T) {
	params := json.RawMessage(`{
		"name": "query",
		"arguments": {
			"sql": "select 1",
			"region": "us-east-1",
			"config": { "debug": true }
		}
	}`)

	headers := GenerateParamHeaders(headerTool(), params)
	assert.Equal(t, "us-east-1", headers[HeaderParamPrefix+"Region"])
	assert.Equal(t, "true", headers[HeaderParamPrefix+"Debug"])
	assert.NotContains(t, headers, HeaderParamPrefix+"sql", "unannotated parameters stay in the body")
}

// GenerateParamHeadersWithBindings mirrors what GenerateParamHeaders does
// from bindings extracted once, and nothing without bindings.
func TestGenerateParamHeadersWithBindings(t *testing.T) {
	params := json.RawMessage(`{"name":"query","arguments":{"sql":"select 1","region":"us-east-1","config":{"debug":true}}}`)
	bindings := ExtractParamHeaderBindings(headerTool())
	require.Len(t, bindings, 2)
	assert.Equal(t, GenerateParamHeaders(headerTool(), params), GenerateParamHeadersWithBindings(bindings, params))
	assert.Equal(t, map[string]string{HeaderParamPrefix + "Region": "us-east-1"},
		GenerateParamHeadersWithBindings([]ParamHeaderBinding{{Path: []string{"region"}, Header: "Region"}}, params),
		"only the bindings given are mirrored")
	assert.Nil(t, GenerateParamHeadersWithBindings(nil, params))
	assert.Nil(t, GenerateParamHeadersWithBindings(bindings, json.RawMessage(`{"name":"query"}`)), "a call without arguments mirrors nothing")
}

func TestGenerateParamHeadersSkipsAbsentArguments(t *testing.T) {
	params := json.RawMessage(`{"name":"query","arguments":{"sql":"select 1"}}`)
	assert.Empty(t, GenerateParamHeaders(headerTool(), params))
}

// TestValidateParamHeaders checks that headers mirroring the body pass, and
// that a missing header, a header disagreeing with the body, or a header for
// an absent parameter is rejected as a header mismatch.
func TestValidateParamHeaders(t *testing.T) {
	tool := headerTool()
	params := json.RawMessage(`{
		"name": "query",
		"arguments": { "region": "us-east-1", "config": { "debug": true } }
	}`)

	t.Run("mirrored headers pass", func(t *testing.T) {
		header := http.Header{}
		for name, value := range GenerateParamHeaders(tool, params) {
			header.Set(name, value)
		}
		assert.NoError(t, ValidateParamHeaders(header.Get, tool, params))
	})

	t.Run("a missing header is rejected", func(t *testing.T) {
		header := http.Header{}
		header.Set(HeaderParamPrefix+"Debug", "true")
		err := ValidateParamHeaders(header.Get, tool, params)
		require.Error(t, err)
		assert.True(t, IsHeaderMismatch(err))
	})

	t.Run("a header disagreeing with the body is rejected", func(t *testing.T) {
		header := http.Header{}
		header.Set(HeaderParamPrefix+"Region", "eu-west-1")
		header.Set(HeaderParamPrefix+"Debug", "true")
		err := ValidateParamHeaders(header.Get, tool, params)
		require.Error(t, err)
		assert.True(t, IsHeaderMismatch(err))
	})

	t.Run("a header for an absent parameter is rejected", func(t *testing.T) {
		absent := json.RawMessage(`{"name":"query","arguments":{}}`)
		header := http.Header{}
		header.Set(HeaderParamPrefix+"Region", "us-east-1")
		err := ValidateParamHeaders(header.Get, tool, absent)
		require.Error(t, err)
		assert.True(t, IsHeaderMismatch(err))
	})
}

// An empty string argument is mirrored as a header with an empty value. A
// lookup that reports presence tells that header apart from a missing one.
func TestValidateParamHeadersLookupEmptyString(t *testing.T) {
	tool := headerTool()
	emptyRegion := json.RawMessage(`{"name":"query","arguments":{"region":""}}`)

	generated := GenerateParamHeaders(tool, emptyRegion)
	require.Contains(t, generated, HeaderParamPrefix+"Region")
	assert.Empty(t, generated[HeaderParamPrefix+"Region"])

	lookup := func(header http.Header) func(string) (string, bool) {
		return func(name string) (string, bool) {
			values := header.Values(name)
			if len(values) == 0 {
				return "", false
			}
			return values[0], true
		}
	}
	emptyHeader := http.Header{HeaderParamPrefix + "Region": {""}}

	t.Run("an empty header matches an empty argument", func(t *testing.T) {
		assert.NoError(t, ValidateParamHeadersLookup(lookup(emptyHeader), tool, emptyRegion))
	})

	t.Run("a missing header does not", func(t *testing.T) {
		err := ValidateParamHeadersLookup(lookup(http.Header{}), tool, emptyRegion)
		require.Error(t, err)
		assert.True(t, IsHeaderMismatch(err))
	})

	t.Run("an empty header does not match a non-empty argument", func(t *testing.T) {
		params := json.RawMessage(`{"name":"query","arguments":{"region":"us-east-1"}}`)
		err := ValidateParamHeadersLookup(lookup(emptyHeader), tool, params)
		require.Error(t, err)
		assert.True(t, IsHeaderMismatch(err))
	})

	t.Run("an empty header for an absent argument is still ignored", func(t *testing.T) {
		absent := json.RawMessage(`{"name":"query","arguments":{}}`)
		assert.NoError(t, ValidateParamHeadersLookup(lookup(emptyHeader), tool, absent))
	})

	t.Run("ValidateParamHeaders cannot tell the empty header from a missing one", func(t *testing.T) {
		err := ValidateParamHeaders(emptyHeader.Get, tool, emptyRegion)
		require.Error(t, err)
		assert.True(t, IsHeaderMismatch(err))
	})
}

// TestValidateParamHeadersWithBindings checks that the bindings passed in,
// not the tool's schema, decide which headers are validated.
func TestValidateParamHeadersWithBindings(t *testing.T) {
	tool := headerTool()
	params := json.RawMessage(`{"name":"query","arguments":{"region":"us-east-1"}}`)
	lookup := func(name string) (string, bool) {
		if name == HeaderParamPrefix+"Region" {
			return "eu-west-1", true
		}
		return "", false
	}

	// The schema would refuse this mismatch; the given bindings decide instead.
	assert.NoError(t, ValidateParamHeadersWithBindings(lookup, nil, params))
	err := ValidateParamHeadersWithBindings(lookup, ExtractParamHeaderBindings(tool), params)
	require.Error(t, err)
	assert.True(t, IsHeaderMismatch(err))
}

// Params without an arguments object hold no bound value, so a header with a
// value is a mismatch there as it is beside an object without the parameter,
// and an empty header or none is not (Transports.md rows 34 and 36).
func TestValidateParamHeadersWithoutAnArgumentsObject(t *testing.T) {
	tool := headerTool()
	region := http.Header{HeaderParamPrefix + "Region": {"eu-west-1"}}
	empty := http.Header{HeaderParamPrefix + "Region": {""}}
	lookup := func(header http.Header) func(string) (string, bool) {
		return func(name string) (string, bool) {
			values := header.Values(name)
			if len(values) == 0 {
				return "", false
			}
			return values[0], true
		}
	}
	for name, params := range map[string]string{
		"arguments omitted":    `{"name":"query"}`,
		"arguments null":       `{"name":"query","arguments":null}`,
		"arguments a string":   `{"name":"query","arguments":"region"}`,
		"arguments an array":   `{"name":"query","arguments":[{"region":"eu-west-1"}]}`,
		"params null":          `null`,
		"params omitted":       ``,
		"params not an object": `"query"`,
		"arguments elsewhere":  `{"name":"query","_meta":{"arguments":{"region":"eu-west-1"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateParamHeadersLookup(lookup(region), tool, json.RawMessage(params))
			require.Error(t, err, "a Region header beside %s", params)
			assert.True(t, IsHeaderMismatch(err))
			assert.ErrorContains(t, err, `absent or null parameter "region"`)

			assert.NoError(t, ValidateParamHeadersLookup(lookup(empty), tool, json.RawMessage(params)), "an empty header")
			assert.NoError(t, ValidateParamHeadersLookup(lookup(http.Header{}), tool, json.RawMessage(params)), "no header")
		})
	}
}

func TestValidateParamHeaderAnnotations(t *testing.T) {
	tests := []struct {
		name    string
		schema  string
		wantErr string
	}{
		{
			name:   "a valid annotation is accepted",
			schema: `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"A"}}}`,
		},
		{
			name:    "non-primitive types are rejected",
			schema:  `{"type":"object","properties":{"a":{"type":"array","x-mcp-header":"A"}}}`,
			wantErr: "primitive types",
		},
		{
			name:    "empty header names are rejected",
			schema:  `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":""}}}`,
			wantErr: "non-empty string",
		},
		{
			name:    "invalid token characters are rejected",
			schema:  `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"bad header"}}}`,
			wantErr: "invalid character",
		},
		{
			name: "case-insensitive duplicates are rejected",
			schema: `{"type":"object","properties":{
				"a":{"type":"string","x-mcp-header":"Dup"},
				"b":{"type":"string","x-mcp-header":"dup"}
			}}`,
			wantErr: "duplicate",
		},
		{
			name: "duplicates across nesting levels are rejected",
			schema: `{"type":"object","properties":{
				"a":{"type":"string","x-mcp-header":"Dup"},
				"nested":{"type":"object","properties":{"b":{"type":"string","x-mcp-header":"Dup"}}}
			}}`,
			wantErr: "duplicate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool := &Tool{Name: "t", RawInputSchema: json.RawMessage(tt.schema)}
			err := ValidateParamHeaderAnnotations(tool)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestParamHeaderRejectsUnsafeIntegers(t *testing.T) {
	tool := &Tool{
		Name:           "t",
		RawInputSchema: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer","x-mcp-header":"N"}}}`),
	}

	// Integers beyond the JavaScript safe range, and non-integers, cannot be
	// represented faithfully and so are not mirrored.
	for _, arguments := range []string{
		`{"n": 9007199254740993}`,
		`{"n": 1.5}`,
		`{"n": 16.000000000000001}`,
	} {
		params := json.RawMessage(`{"name":"t","arguments":` + arguments + `}`)
		assert.Empty(t, GenerateParamHeaders(tool, params), "arguments %s", arguments)
	}
}

func TestParamHeaderAnnotationsSurviveTypeArrays(t *testing.T) {
	// JSON Schema allows a type union, and protocol version 2026-07-28 widened
	// input schemas to the full 2020-12 vocabulary. A property using the array
	// form must not disable header handling for the whole tool.
	tool := &Tool{
		Name: "query",
		RawInputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"note":   { "type": ["string", "null"] },
				"region": { "type": "string", "x-mcp-header": "Region" }
			}
		}`),
	}

	bindings := ExtractParamHeaderBindings(tool)
	require.Len(t, bindings, 1, "the annotated property must still be found")
	assert.Equal(t, "Region", bindings[0].Header)

	params := json.RawMessage(`{"name":"query","arguments":{"region":"us-east-1"}}`)
	assert.Equal(t, "us-east-1", GenerateParamHeaders(tool, params)[HeaderParamPrefix+"Region"])

	assert.NoError(t, ValidateParamHeaderAnnotations(tool))
}

func TestParamHeaderAnnotationsRejectedOnNullableTypeUnion(t *testing.T) {
	// A union is only acceptable if every member is a permitted primitive.
	tool := &Tool{
		Name: "query",
		RawInputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"region": { "type": ["string", "null"], "x-mcp-header": "Region" }
			}
		}`),
	}

	err := ValidateParamHeaderAnnotations(tool)
	require.Error(t, err, "null is not a header-representable type")
	assert.Contains(t, err.Error(), "primitive types")
}

func TestParamHeaderAnnotationsToleratesUnreadableSchema(t *testing.T) {
	// A schema that cannot be parsed degrades rather than failing
	// registration, matching this package's policy for schemas that fail to
	// compile. No headers can be derived from it either, so nothing is
	// smuggled past validation.
	tool := &Tool{
		Name:           "broken",
		RawInputSchema: json.RawMessage(`{"type": "object", "properties": {`),
	}

	assert.NoError(t, ValidateParamHeaderAnnotations(tool))
	assert.Empty(t, ExtractParamHeaderBindings(tool))
}

// TestParamHeaderAnnotationsFoundHoweverTheKeyIsWritten pins that a schema is
// read for annotations whenever it may hold one, the key written with a JSON
// escape among them, which both decodes unescape; a schema without the key
// is not read.
func TestParamHeaderAnnotationsFoundHoweverTheKeyIsWritten(t *testing.T) {
	// The key with its h as a \u escape, built from pieces.
	escaped := "x-mcp-\\" + "u0068eader"
	schema := func(property string) json.RawMessage {
		return json.RawMessage(`{"type":"object","properties":{"a":` + property + `}}`)
	}
	for name, raw := range map[string]json.RawMessage{
		"escaped key on an array":    schema(`{"type":"array","` + escaped + `":"A"}`),
		"escaped key under items":    json.RawMessage(`{"type":"object","items":{"` + escaped + `":"A"}}`),
		"escaped key, schema unread": json.RawMessage(`{"properties":{"a":{"` + escaped + `":"A"`),
	} {
		t.Run(name, func(t *testing.T) {
			tool := &Tool{Name: "t", RawInputSchema: raw}
			if name == "escaped key, schema unread" {
				assert.NoError(t, ValidateParamHeaderAnnotations(tool), "an unreadable schema is tolerated")
				assert.Empty(t, ExtractParamHeaderBindings(tool))
				return
			}
			assert.Error(t, ValidateParamHeaderAnnotations(tool))
		})
	}
	t.Run("binds escaped key", func(t *testing.T) {
		tool := &Tool{Name: "t", RawInputSchema: schema(`{"type":"string","` + escaped + `":"A"}`)}
		assert.Equal(t, map[string]string{"Mcp-Param-A": "v"},
			GenerateParamHeaders(tool, json.RawMessage(`{"arguments":{"a":"v"}}`)))
	})

	plain := &Tool{Name: "t", RawInputSchema: schema(`{"type":"string","description":"no header-key here"}`)}
	assert.NoError(t, ValidateParamHeaderAnnotations(plain))
	assert.Empty(t, ExtractParamHeaderBindings(plain))
}

// TestParamHeaderKeywordsAreCaseSensitive pins that x-mcp-header, type and
// properties count only as JSON Schema spells them, as JSON keys are
// case-sensitive: a key in another case is an unknown keyword, so it is not
// an annotation, is not validated, and binds no header.
func TestParamHeaderKeywordsAreCaseSensitive(t *testing.T) {
	args := json.RawMessage(`{"arguments":{"a":"v","b":{"c":"w"}}}`)
	for name, raw := range map[string]string{
		"upper-case key":         `{"type":"object","properties":{"a":{"type":"array","X-MCP-HEADER":""}}}`,
		"mixed-case key":         `{"type":"object","properties":{"a":{"type":"array","X-Mcp-Header":"bad header"}}}`,
		"key under Properties":   `{"type":"object","Properties":{"a":{"type":"string","x-mcp-header":"A"}}}`,
		"key beside a Type":      `{"type":"object","properties":{"a":{"Type":"string","x-mcp-header":"A"}}}`,
		"key under a nested one": `{"type":"object","properties":{"b":{"type":"object","PROPERTIES":{"c":{"type":"string","x-mcp-header":"C"}}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			tool := &Tool{Name: "t", RawInputSchema: json.RawMessage(raw)}
			err := ValidateParamHeaderAnnotations(tool)
			if name == "key beside a Type" {
				// The annotation counts; the property declares no type.
				assert.ErrorContains(t, err, "primitive types")
				return
			}
			assert.NoError(t, err)
			assert.Empty(t, GenerateParamHeaders(tool, args))
		})
	}
	t.Run("the exact key beside one in another case", func(t *testing.T) {
		tool := &Tool{Name: "t", RawInputSchema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string","X-MCP-HEADER":"B","x-mcp-header":"A"}}}`)}
		require.NoError(t, ValidateParamHeaderAnnotations(tool))
		assert.Equal(t, map[string]string{"Mcp-Param-A": "v"}, GenerateParamHeaders(tool, args))
	})
}

// A schema the annotations cannot be read from is tolerated, as one that
// does not parse is: trailing data after it, a property that is a boolean
// schema, or properties that is not an object. A deeply nested schema is
// read, its annotation bound and checked.
func TestParamHeaderAnnotationsReadOrToleratedWhateverTheShape(t *testing.T) {
	for name, raw := range map[string]string{
		"trailing data":            `{"type":"object","properties":{"a":{"type":"array","x-mcp-header":"A"}}} {}`,
		"a boolean property":       `{"type":"object","properties":{"b":true,"a":{"type":"array","x-mcp-header":"A"}}}`,
		"properties not an object": `{"type":"object","properties":{"a":{"type":"array","x-mcp-header":"A"},"b":{"type":"object","properties":[]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			tool := &Tool{Name: "t", RawInputSchema: json.RawMessage(raw)}
			assert.NoError(t, ValidateParamHeaderAnnotations(tool))
			assert.Empty(t, ExtractParamHeaderBindings(tool))
		})
	}

	t.Run("nested 3000 deep", func(t *testing.T) {
		const depth = 3000
		nested := func(header string) json.RawMessage {
			var b strings.Builder
			b.WriteString(`{"type":"object"`)
			for range depth {
				b.WriteString(`,"properties":{"n":{"type":"object"`)
			}
			b.WriteString(`,"properties":{"leaf":{"type":"string","x-mcp-header":"` + header + `"}}`)
			b.WriteString(strings.Repeat(`}}`, depth))
			b.WriteString(`}`)
			return json.RawMessage(b.String())
		}
		good := &Tool{Name: "t", RawInputSchema: nested("Leaf")}
		require.NoError(t, ValidateParamHeaderAnnotations(good))
		bindings := ExtractParamHeaderBindings(good)
		require.Len(t, bindings, 1)
		assert.Len(t, bindings[0].Path, depth+1)
		assert.Equal(t, "Leaf", bindings[0].Header)
		assert.Error(t, ValidateParamHeaderAnnotations(&Tool{Name: "t", RawInputSchema: nested("bad header")}))
	})
}

// A boolean schema is a schema with no keywords (JSON Schema 2020-12, which
// input schemas may use whole), so a property that is one, at any depth, hides
// none of the annotations beside it: they bind, a client mirrors them, and a
// header that disagrees with the body or is missing is a mismatch.
func TestParamHeaderBindingsSurviveABooleanSubschema(t *testing.T) {
	region := `"region":{"type":"string","x-mcp-header":"Region"}`
	for name, raw := range map[string]string{
		"a true property":                 `{"type":"object","properties":{` + region + `,"extra":true}}`,
		"a false property":                `{"type":"object","properties":{"never":false,` + region + `}}`,
		"a boolean property nested":       `{"type":"object","properties":{` + region + `,"o":{"type":"object","properties":{"b":true}}}}`,
		"a boolean beside a nested one":   `{"type":"object","properties":{"o":{"type":"object","properties":{"b":true,` + region + `}}}}`,
		"a boolean under another keyword": `{"type":"object","properties":{` + region + `,"list":{"type":"array","items":false}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			tool := &Tool{Name: "t", RawInputSchema: json.RawMessage(raw)}
			require.NoError(t, ValidateParamHeaderAnnotations(tool))
			bindings := ExtractParamHeaderBindings(tool)
			require.Len(t, bindings, 1, "the bindings read from %s", raw)
			assert.Equal(t, "Region", bindings[0].Header)

			params := json.RawMessage(`{"name":"t","arguments":{"region":"us-east-1","o":{"region":"us-east-1"}}}`)
			assert.Equal(t, map[string]string{"Mcp-Param-Region": "us-east-1"}, GenerateParamHeaders(tool, params))
			for header, value := range map[string]http.Header{
				"a mismatching header": {HeaderParamPrefix + "Region": {"eu-west-1"}},
				"a missing header":     {},
			} {
				err := ValidateParamHeaders(value.Get, tool, params)
				require.Error(t, err, header)
				assert.True(t, IsHeaderMismatch(err), header)
			}
		})
	}
}

// A schema holding a boolean subschema keeps the tolerance it had when it
// could not be read: an annotation on a property a header cannot carry is not
// refused and binds nothing, while the annotations beside it bind.
func TestParamHeaderAnnotationBesideABooleanSubschemaIsToleratedAlone(t *testing.T) {
	tool := &Tool{Name: "t", RawInputSchema: json.RawMessage(`{"type":"object","properties":{` +
		`"b":true,"a":{"type":"array","x-mcp-header":"A"},"region":{"type":"string","x-mcp-header":"Region"}}}`)}
	require.NoError(t, ValidateParamHeaderAnnotations(tool))
	assert.Equal(t, []ParamHeaderBinding{{Path: []string{"region"}, Header: "Region"}}, ExtractParamHeaderBindings(tool))
}

// Beside a boolean subschema the annotations are tolerated, not refused, so
// only those row 10 of the tools rules allows bind: a header-name token, unique
// case-insensitively among the schema's bindings. One that breaks it binds
// nothing, and two names alike in case bind neither: a client mirrors no header
// it cannot send (row 11 would drop the whole tool), and a call that sends what
// a client generates is never refused against a binding it could not satisfy.
// An annotation that binds nothing shares no name and hides nothing below it.
func TestParamHeaderBindingsBesideABooleanSubschemaAreValidOnly(t *testing.T) {
	zone := `"zone":{"type":"string","x-mcp-header":"Zone"}`
	also := map[string][]ParamHeaderBinding{
		"an object sharing a name with a string":                    {{Path: []string{"s"}, Header: "Dup"}},
		"an untyped property sharing a name with a string":          {{Path: []string{"s"}, Header: "dup"}},
		"a string-or-object below a string sharing with an integer": {{Path: []string{"z"}, Header: "area"}},
		"a string below an object":                                  {{Path: []string{"o", "x"}, Header: "X"}},
		"a string below a name with a space":                        {{Path: []string{"o", "x"}, Header: "X"}},
	}
	for name, raw := range map[string]string{
		"two names alike in case": `{"type":"object","properties":{"extra":true,` + zone +
			`,"a":{"type":"string","x-mcp-header":"Region"},"b":{"type":"string","x-mcp-header":"region"}}}`,
		"two names alike, one nested": `{"type":"object","properties":{"extra":true,` + zone +
			`,"a":{"type":"string","x-mcp-header":"Region"},"o":{"type":"object","properties":{"b":{"type":"string","x-mcp-header":"REGION"}}}}}`,
		"a name with a space":            `{"type":"object","properties":{"extra":true,` + zone + `,"a":{"type":"string","x-mcp-header":"Re gion"}}}`,
		"a name with a non-ASCII letter": `{"type":"object","properties":{"extra":true,` + zone + `,"a":{"type":"string","x-mcp-header":"Régión"}}}`,
		"a name with a colon":            `{"type":"object","properties":{"extra":true,` + zone + `,"a":{"type":"string","x-mcp-header":"Re:gion"}}}`,
		"an object below an object": `{"type":"object","properties":{"extra":true,` + zone +
			`,"o":{"type":"object","x-mcp-header":"O","properties":{"x":{"type":"object","x-mcp-header":"X"}}}}}`,
		"a name with a space below another": `{"type":"object","properties":{"extra":true,` + zone +
			`,"o":{"type":"string","x-mcp-header":"a b","properties":{"x":{"type":"string","x-mcp-header":"c d"}}}}}`,
		"two names alike, one below an object": `{"type":"object","properties":{"extra":true,` + zone +
			`,"z":{"type":"string","x-mcp-header":"Dup"},"o":{"type":"object","x-mcp-header":"O","properties":{"x":{"type":"string","x-mcp-header":"Dup"}}}}}`,
		"an object sharing a name with a string": `{"type":"object","properties":{"extra":true,` + zone +
			`,"o":{"type":"object","x-mcp-header":"Dup"},"s":{"type":"string","x-mcp-header":"Dup"}}}`,
		"an untyped property sharing a name with a string": `{"type":"object","properties":{"extra":true,` + zone +
			`,"o":{"x-mcp-header":"DUP"},"s":{"type":"string","x-mcp-header":"dup"}}}`,
		"a string-or-object below a string sharing with an integer": `{"type":"object","properties":{"extra":true,` + zone +
			`,"a":{"type":"string","properties":{"o":{"type":["string","object"],"x-mcp-header":"Area"}}},"z":{"type":"integer","x-mcp-header":"area"}}}`,
		"a string below an object": `{"type":"object","properties":{"extra":true,` + zone +
			`,"o":{"type":"object","x-mcp-header":"O","properties":{"x":{"type":"string","x-mcp-header":"X"}}}}}`,
		"a string below a name with a space": `{"type":"object","properties":{"extra":true,` + zone +
			`,"o":{"type":"string","x-mcp-header":"a b","properties":{"x":{"type":"string","x-mcp-header":"X"}}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			tool := &Tool{Name: "t", RawInputSchema: json.RawMessage(raw)}
			require.NoError(t, ValidateParamHeaderAnnotations(tool))
			want := append([]ParamHeaderBinding{{Path: []string{"zone"}, Header: "Zone"}}, also[name]...)
			assert.ElementsMatch(t, want, ExtractParamHeaderBindings(tool))

			params := json.RawMessage(`{"name":"t","arguments":{"zone":"z","a":"x","b":"y","o":{"b":"y"}}}`)
			generated := GenerateParamHeaders(tool, params)
			assert.Equal(t, map[string]string{"Mcp-Param-Zone": "z"}, generated)
			sent := http.Header{}
			for header, value := range generated {
				sent.Set(header, value)
			}
			assert.NoError(t, ValidateParamHeaders(sent.Get, tool, params), "the headers a client generates")
		})
	}
}

// A raw schema without the key is not decoded to look for annotations, at
// registration or on a client's call: both checks allocate nothing.
func TestParamHeaderAnnotationsNotLookedForInASchemaWithoutTheKey(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	tool := &Tool{Name: "t", RawInputSchema: json.RawMessage(`{"type":"object","properties":{"a-b":{"type":"string"}}}`)}
	params := json.RawMessage(`{"arguments":{"a-b":"v"}}`)
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = ValidateParamHeaderAnnotations(tool) }))
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = GenerateParamHeaders(tool, params) }))
}

// A structured schema whose maps hold no x-mcp-header key, as a client
// decodes a listed tool's, is not encoded to look for one: validating it
// and reading its bindings allocate nothing, though a value names the key.
func TestParamHeaderAnnotationsNotLookedForInAStructuredSchemaWithoutTheKey(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	var tool Tool
	require.NoError(t, json.Unmarshal([]byte(`{"name":"t","inputSchema":{"type":"object","title":"x-mcp-header",`+
		`"$defs":{"d":{"type":"string"}},"properties":{"a":{"type":"string","description":"x-mcp-header","enum":["x",1.5,true,null]},`+
		`"o":{"type":"object","properties":{"b":{"type":"integer"}}}},"additionalProperties":{"type":"string"}}}`), &tool))
	require.Empty(t, tool.RawInputSchema, "the schema is structured")
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = ValidateParamHeaderAnnotations(&tool) }))
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = ExtractParamHeaderBindings(&tool) }))
	assert.Zero(t, testing.AllocsPerRun(100, func() { _, _ = extractParamHeaderBindingsWithin(&tool, testBindingBudget) }))
}

// TestParamHeaderIntegerAndBooleanValuesMustAgreeWithTheBody pins how a
// mirrored integer or boolean is compared: the header is read as a number,
// so a fraction of zero is the same integer, while a real fraction, text,
// whitespace, an overflow or a value outside the JavaScript safe range is a
// mismatch; a boolean must be spelled exactly as JSON spells it; a body
// value the header cannot carry is a mismatch even when the header repeats
// it.
func TestParamHeaderIntegerAndBooleanValuesMustAgreeWithTheBody(t *testing.T) {
	tool := &Tool{
		Name: "t",
		RawInputSchema: json.RawMessage(`{"type":"object","properties":{
			"n": {"type": "integer", "x-mcp-header": "N"},
			"b": {"type": "boolean", "x-mcp-header": "B"}
		}}`),
	}

	tests := []struct {
		name      string
		arguments string
		header    string
		value     string
		wantErr   string // "" accepts; otherwise the mismatch reason must contain it
	}{
		{"integer spelled as the body", `{"n": 42}`, "N", "42", ""},
		{"negative integer", `{"n": -7}`, "N", "-7", ""},
		{"integer with a zero fraction", `{"n": 42}`, "N", "42.0", ""},
		{"integer in exponent form", `{"n": 42}`, "N", "4.2e1", ""},
		{"integer with a real fraction", `{"n": 42}`, "N", "42.5", "does not match"},
		{"integer as text", `{"n": 42}`, "N", "abc", "does not match"},
		{"integer with leading whitespace", `{"n": 42}`, "N", " 42", "does not match"},
		{"integer that overflows a float", `{"n": 42}`, "N", "1e400", "does not match"},
		{"integer outside the safe range in the header", `{"n": 42}`, "N", "9007199254740993", "does not match"},
		{"body integer outside the safe range", `{"n": 9007199254740993}`, "N", "9007199254740993", "not a primitive type"},
		{"body number with a fraction", `{"n": 1.5}`, "N", "1.5", "not a primitive type"},
		{"body number a float64 rounds to an integer", `{"n": 42.000000000000001}`, "N", "42", "not a primitive type"},
		{"boolean spelled as JSON", `{"b": true}`, "B", "true", ""},
		{"boolean capitalised", `{"b": true}`, "B", "True", "does not match"},
		{"boolean as a digit", `{"b": false}`, "B", "0", "does not match"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := json.RawMessage(`{"name":"t","arguments":` + tt.arguments + `}`)
			header := http.Header{}
			header.Set(HeaderParamPrefix+tt.header, tt.value)

			err := ValidateParamHeaders(header.Get, tool, params)

			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, IsHeaderMismatch(err), "expected a header mismatch, got %v", err)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// An integer header matches its body value when spelled as a JSON number,
// 16.0 and 1.6e1 included. strconv.ParseFloat alone also reads a sign,
// leading zeros, Go's hex floats and digit separators as 16, where a gateway
// reading the header as a JSON number reads another value or none.
func TestParamHeaderIntegerMatchesOnlyAsAJSONNumber(t *testing.T) {
	tool := &Tool{
		Name:           "t",
		RawInputSchema: json.RawMessage(`{"type":"object","properties":{"tenant":{"type":"integer","x-mcp-header":"Tenant"}}}`),
	}
	params := json.RawMessage(`{"name":"t","arguments":{"tenant":16}}`)
	for value, accepted := range map[string]bool{
		"16": true, "16.0": true, "1.6e1": true, "160e-1": true, "=?base64?MS42ZTE=?=": true,
		"+16": false, "016": false, "0x10p0": false, "0X10P0": false, "0x1_0p0": false, "0x8p1": false,
		"16.": false, ".16e2": false, "1_6": false, "=?base64?MHgxMHAw?=": false,
	} {
		header := http.Header{}
		header.Set(HeaderParamPrefix+"Tenant", value)
		err := ValidateParamHeaders(header.Get, tool, params)
		if accepted {
			assert.NoError(t, err, "header %q", value)
			continue
		}
		if assert.Error(t, err, "header %q", value) {
			assert.True(t, IsHeaderMismatch(err), "header %q: expected a header mismatch, got %v", value, err)
			assert.ErrorContains(t, err, "does not match", "header %q", value)
		}
	}
}

// An integer header matches when its exact value is the integer the call
// binds: 16.000000000000001 rounds to 16 as a float64, but a gateway reading
// the header as an exact JSON number reads another value. A body read exactly
// as well: one that only rounds to an integer is no integer, whatever the
// header says.
func TestParamHeaderIntegerMatchesTheBoundValueExactly(t *testing.T) {
	tool := &Tool{
		Name:           "t",
		RawInputSchema: json.RawMessage(`{"type":"object","properties":{"tenant":{"type":"integer","x-mcp-header":"Tenant"}}}`),
	}
	for _, tc := range []struct {
		body, header string
		want         string // "" accepts; otherwise the mismatch reason must contain it
	}{
		{"16", "16", ""},
		{"16", "16.0", ""},
		{"16", "1.6e1", ""},
		{"16", "160e-1", ""},
		{"0", "-0", ""},
		{"9007199254740991", "9007199254740991", ""},
		{"16.0", "16", ""},
		{"1.6e1", "16", ""},
		{"-0", "0", ""},
		{"16", "16.000000000000001", "does not match"},
		{"16", "15.9999999999999999", "does not match"},
		{"16", "1.6000000000000001e1", "does not match"},
		{"0", "1e-400", "does not match"},
		{"0", "-1e-400", "does not match"},
		{"9007199254740991", "9007199254740990.6", "does not match"},
		{"16.000000000000001", "16", "not a primitive type"},
		{"15.9999999999999999", "16", "not a primitive type"},
		{"1.6000000000000001e1", "16", "not a primitive type"},
		{"1e-400", "0", "not a primitive type"},
		{"16.000000000000001", "16.000000000000001", "not a primitive type"},
	} {
		params := json.RawMessage(`{"name":"t","arguments":{"tenant":` + tc.body + `}}`)
		header := http.Header{}
		header.Set(HeaderParamPrefix+"Tenant", tc.header)
		err := ValidateParamHeaders(header.Get, tool, params)
		if tc.want == "" {
			assert.NoError(t, err, "body %s, header %q", tc.body, tc.header)
			continue
		}
		if assert.Error(t, err, "body %s, header %q", tc.body, tc.header) {
			assert.True(t, IsHeaderMismatch(err), "body %s, header %q: expected a header mismatch, got %v", tc.body, tc.header, err)
			assert.ErrorContains(t, err, tc.want, "body %s, header %q", tc.body, tc.header)
		}
	}
}

// lowerHeaderName lowers a header name as strings.ToLower does, so two
// names are shared exactly when they were before: an ASCII name, one past
// ASCII, invalid UTF-8, and letters whose lower case is another length.
func FuzzLowerHeaderNameIsStringsToLower(f *testing.F) {
	for _, name := range []string{
		"", "zone", "Zone", "ZONE", "a-b_C.D~9", "H1" + strings.Repeat("X", 4000),
		strings.Repeat("a", 300) + strings.Repeat("Zz", 300), strings.Repeat("y", 255) + "Q",
		"Régión", "RÉGIÓN", "İstanbul", "Kelvin", "ẞ", "\xff", "\x80", "A\xffB", "Z\xc3", "a\x00B",
	} {
		f.Add(name)
	}
	f.Fuzz(func(t *testing.T, name string) {
		if got, want := lowerHeaderName(name), strings.ToLower(name); got != want {
			t.Fatalf("lowerHeaderName(%q) = %q, strings.ToLower gives %q", name, got, want)
		}
	})
}

// A header name holding no upper-case letter is its own lower case, and one
// holding some is copied once.
func TestLowerHeaderNameCopiesOnlyANameWithAnUpperCaseLetter(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	long := "h1" + strings.Repeat("x", 4000)
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = lowerHeaderName(long) }))
	upper := "H1" + strings.Repeat("X", 4000)
	assert.Equal(t, 1.0, testing.AllocsPerRun(100, func() { _ = lowerHeaderName(upper) }))
}
