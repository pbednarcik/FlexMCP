package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/pbednarcik/flexmcp/internal/headervalue"
	"github.com/pbednarcik/flexmcp/internal/paramheaders"
)

// Standard MCP HTTP header names.
//
// Protocol version 2026-07-28 requires Mcp-Method and Mcp-Name on Streamable
// HTTP POST requests so that gateways, rate limiters, and WAFs can route and
// meter on headers instead of parsing JSON bodies (SEP-2243).
const (
	// HeaderProtocolVersion carries the MCP protocol version of a request.
	HeaderProtocolVersion = "Mcp-Protocol-Version"

	// HeaderSessionID carries a protocol-level session identifier.
	//
	// Removed in protocol version 2026-07-28 (SEP-2567): servers serving that
	// version ignore it and never mint or echo session IDs.
	HeaderSessionID = "Mcp-Session-Id"

	// HeaderLastEventID requests replay of a broken SSE stream.
	//
	// Stream resumability was removed in protocol version 2026-07-28
	// (SEP-2575): a broken stream loses the in-flight request, and the client
	// must re-issue it with a new request ID.
	HeaderLastEventID = "Last-Event-ID"

	// HeaderMethod mirrors the JSON-RPC method of the request body.
	HeaderMethod = "Mcp-Method"

	// HeaderName mirrors params.name (tools/call, prompts/get) or params.uri
	// (resources/read) from the request body.
	HeaderName = "Mcp-Name"

	// HeaderParamPrefix is prepended to the x-mcp-header annotation value to
	// form the header carrying a tool parameter.
	HeaderParamPrefix = "Mcp-Param-"
)

// Base64 sentinel wrapper used to carry header values that cannot be
// represented safely as plain ASCII (SEP-2243).
const (
	base64HeaderPrefix = "=?base64?"
	base64HeaderSuffix = "?="
)

// maxSafeInteger and minSafeInteger bound the integer values that can be
// faithfully represented as IEEE-754 double-precision floats.
const (
	maxSafeInteger = 1<<53 - 1
	minSafeInteger = -(1<<53 - 1)
)

// RequiresStandardHeaders reports whether requests using the given protocol
// version must carry the standard Mcp-Method and Mcp-Name headers.
func RequiresStandardHeaders(protocolVersion string) bool {
	return IsModernProtocol(protocolVersion)
}

// MethodRequiresNameHeader reports whether the Mcp-Name header is required for
// the given method.
func MethodRequiresNameHeader(method MCPMethod) bool {
	switch method {
	case MethodToolsCall, MethodResourcesRead, MethodPromptsGet:
		return true
	default:
		return methodNamesATask(method)
	}
}

// methodNamesATask reports whether method is one of the Tasks extension's
// requests that name a task; a header mismatch on one never echoes the id.
func methodNamesATask(method MCPMethod) bool {
	switch method {
	case MethodTasksGet, MethodTasksCancel, MethodTasksUpdate:
		return true
	default:
		return false
	}
}

// ExtractHeaderName returns the value that belongs in the Mcp-Name header for
// the given method and raw params: params.name for tools/call and prompts/get,
// params.uri for resources/read, params.taskId for tasks/get, tasks/cancel and
// tasks/update. It reports false when the method does not carry a name.
func ExtractHeaderName(method MCPMethod, params json.RawMessage) (string, bool) {
	switch method {
	case MethodToolsCall:
		var p struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(params, &p) == nil {
			return p.Name, true
		}
	case MethodPromptsGet:
		var p struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(params, &p) == nil {
			return p.Name, true
		}
	case MethodResourcesRead:
		var p struct {
			URI string `json:"uri"`
		}
		if json.Unmarshal(params, &p) == nil {
			return p.URI, true
		}
	case MethodTasksGet, MethodTasksCancel, MethodTasksUpdate:
		var p struct {
			TaskId string `json:"taskId"`
		}
		if json.Unmarshal(params, &p) == nil {
			return p.TaskId, true
		}
	}
	return "", false
}

// EncodeHeaderValue converts a tool parameter value to an HTTP header-safe
// string per the SEP-2243 encoding rules:
//
//   - string: used as-is when it is safe ASCII, otherwise Base64 encoded
//   - int64:  decimal representation
//   - bool:   "true" or "false"
//
// Values containing non-ASCII characters, control characters, or
// leading/trailing whitespace are Base64 encoded with the =?base64?...?=
// wrapper. It reports false when the value is not a supported primitive.
func EncodeHeaderValue(value any) (string, bool) {
	s, ok := primitiveToHeaderString(value)
	if !ok {
		return "", false
	}
	if requiresBase64Encoding(s) {
		return base64HeaderPrefix + base64.StdEncoding.EncodeToString([]byte(s)) + base64HeaderSuffix, true
	}
	return s, true
}

// DecodeHeaderValue decodes a header value that may be wrapped in the
// =?base64?...?= sentinel. It reports false when the wrapper is present but
// the payload is not valid Base64.
func DecodeHeaderValue(value string) (string, bool) {
	if value == "" {
		return value, true
	}
	if encoded, ok := strings.CutPrefix(value, base64HeaderPrefix); ok {
		if encoded, ok = strings.CutSuffix(encoded, base64HeaderSuffix); ok {
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				return "", false
			}
			return string(decoded), true
		}
	}
	return value, true
}

func requiresBase64Encoding(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == ' ' || s[0] == '\t' || s[len(s)-1] == ' ' || s[len(s)-1] == '\t' {
		return true
	}
	for _, c := range s {
		if c < 0x20 || c > 0x7E {
			return true
		}
	}
	// Plain-ASCII values that look like the sentinel must also be encoded, to
	// avoid ambiguity with genuinely encoded values.
	if strings.HasPrefix(s, base64HeaderPrefix) && strings.HasSuffix(s, base64HeaderSuffix) {
		return true
	}
	return false
}

// primitiveToHeaderString formats a permitted x-mcp-header value in its
// canonical header representation.
func primitiveToHeaderString(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case bool:
		return strconv.FormatBool(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case int:
		return strconv.Itoa(v), true
	default:
		return "", false
	}
}

// unmarshalHeaderPrimitive decodes a JSON value into the Go representation
// used for x-mcp-header processing: string, bool, or int64.
//
// Non-integer numbers and integers outside the JavaScript safe range are
// rejected, because the JSON Schema "number" type is not permitted for
// x-mcp-header parameters. So is a number that only rounds to an integer as
// a float64, such as 16.000000000000001: its exact value is none.
func unmarshalHeaderPrimitive(raw json.RawMessage) any {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	switch v := value.(type) {
	case string, bool:
		return v
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) {
			return nil
		}
		if v < minSafeInteger || v > maxSafeInteger || !headervalue.EqualsInteger(string(raw), int64(v)) {
			return nil
		}
		return int64(v)
	default:
		return nil
	}
}

// headerPrimitiveEqual reports whether a decoded header string equals the
// JSON-derived body value. An integer compares numerically and exactly, and
// only from a header spelled as a JSON number (see headervalue.EqualsInteger).
func headerPrimitiveEqual(headerValue string, bodyValue any) bool {
	if bodyInt, ok := bodyValue.(int64); ok {
		return headervalue.EqualsInteger(headerValue, bodyInt)
	}
	expected, ok := primitiveToHeaderString(bodyValue)
	if !ok {
		return false
	}
	return headerValue == expected
}

// ParamHeaderBinding maps a (possibly nested) input-schema property to the
// HTTP header it travels in, as declared by an x-mcp-header annotation.
type ParamHeaderBinding struct {
	// Path is the property-name path from the root of the arguments object.
	Path []string
	// Header is the x-mcp-header annotation value, without the Mcp-Param-
	// prefix.
	Header string
}

// HeaderName returns the full HTTP header name for the binding.
func (b ParamHeaderBinding) HeaderName() string {
	return HeaderParamPrefix + b.Header
}

// headerSchemaProperty captures the subset of a JSON Schema needed for
// x-mcp-header processing.
//
// Type is kept raw because JSON Schema permits either a single type name or an
// array of them, and protocol version 2026-07-28 widened input schemas to the
// full JSON Schema 2020-12 vocabulary. Decoding it into a string would fail the
// whole schema, silently disabling both header generation and annotation
// validation for the tool.
//
// The keywords are read by their exact names (see headerPropertyOf).
type headerSchemaProperty struct {
	Type       json.RawMessage
	XMCPHeader json.RawMessage
	Properties map[string]headerSchemaProperty

	// header is XMCPHeader decoded when it is a string, so that the walks
	// over a schema's bindings do not decode it again; bindableProperties
	// clears it where the annotation does not bind.
	header string
}

// errUnreadableSchema reports a schema, or a properties keyword, that is
// neither a JSON object nor null.
var errUnreadableSchema = errors.New("a schema or its properties is not an object")

// errBooleanSubschema reports a schema read whole that holds a boolean
// subschema among its properties. A boolean schema has no keywords, so it
// hides none of the annotations beside it. Such a schema's annotations are
// tolerated, not refused (see ValidateParamHeaderAnnotations), and only the
// valid ones bind (see keepBindingHeaders).
var errBooleanSubschema = errors.New("a schema holds a boolean subschema")

// headerPropertyOf reads schema, as genericSchema decoded it, into the
// keywords x-mcp-header processing needs. They are read by their exact
// names, as JSON keys and JSON Schema keywords are case-sensitive: a decode
// into struct fields would match a name in any case, and take
// "X-MCP-HEADER" for the annotation or "Properties" for properties. The
// schema was decoded once, so reading it is linear in its size, however
// deep it nests. It fails where a schema or a properties keyword is neither
// an object nor null. A boolean schema is read as one with no keywords, and
// the schema holding it is read whole and reported with errBooleanSubschema.
func headerPropertyOf(schema any) (headerSchemaProperty, error) {
	if schema == nil {
		return headerSchemaProperty{}, nil
	}
	if _, ok := schema.(bool); ok {
		return headerSchemaProperty{}, errBooleanSubschema
	}
	keywords, ok := schema.(map[string]any)
	if !ok {
		return headerSchemaProperty{}, errUnreadableSchema
	}
	var p headerSchemaProperty
	var err, boolean error
	if value, ok := keywords["type"]; ok {
		if p.Type, err = json.Marshal(value); err != nil {
			return headerSchemaProperty{}, err
		}
	}
	if value, ok := keywords["x-mcp-header"]; ok {
		if p.XMCPHeader, err = json.Marshal(value); err != nil {
			return headerSchemaProperty{}, err
		}
		p.header, _ = value.(string)
	}
	switch properties := keywords["properties"].(type) {
	case nil:
	case map[string]any:
		p.Properties = make(map[string]headerSchemaProperty, len(properties))
		for name, property := range properties {
			p.Properties[name], err = headerPropertyOf(property)
			switch {
			case errors.Is(err, errBooleanSubschema):
				boolean = err
			case err != nil:
				return headerSchemaProperty{}, err
			}
		}
	default:
		return headerSchemaProperty{}, errUnreadableSchema
	}
	return p, boolean
}

// typeNames returns the type names declared by the property, accepting both
// the scalar and array forms.
func (p headerSchemaProperty) typeNames() []string {
	if len(p.Type) == 0 {
		return nil
	}
	var single string
	if err := json.Unmarshal(p.Type, &single); err == nil {
		return []string{single}
	}
	var multiple []string
	if err := json.Unmarshal(p.Type, &multiple); err == nil {
		return multiple
	}
	return nil
}

// isHeaderPrimitive reports whether every declared type is one x-mcp-header
// permits. A property with no declared type is not accepted, because the value
// could then be of any shape.
func (p headerSchemaProperty) isHeaderPrimitive() bool {
	names := p.typeNames()
	if len(names) == 0 {
		return false
	}
	for _, name := range names {
		switch name {
		case "string", "integer", "boolean":
		default:
			return false
		}
	}
	return true
}

// schemaHeaderProperties decodes an input schema's JSON (see inputSchemaJSON)
// once, and returns it decoded (see genericSchema) and the subset of its
// fields needed for x-mcp-header processing.
//
// The error is reported separately from an absent schema so that callers which
// must fail closed, such as annotation validation, can tell a schema with no
// annotations apart from one that could not be read. With errBooleanSubschema
// the schema was read whole, and its properties are returned beside it.
func schemaHeaderProperties(schema []byte) (any, map[string]headerSchemaProperty, error) {
	generic, err := genericSchema(schema)
	if err != nil {
		return nil, nil, fmt.Errorf("reading input schema: %w", err)
	}
	root, err := headerPropertyOf(generic)
	switch {
	case errors.Is(err, errBooleanSubschema):
		return generic, root.Properties, fmt.Errorf("reading input schema: %w", err)
	case err != nil:
		return nil, nil, fmt.Errorf("reading input schema: %w", err)
	}
	return generic, root.Properties, nil
}

// inputSchemaJSON returns the tool's input schema as JSON: the raw schema as
// given, else the structured one encoded.
func inputSchemaJSON(tool *Tool) ([]byte, error) {
	if len(tool.RawInputSchema) > 0 {
		return tool.RawInputSchema, nil
	}
	return json.Marshal(tool.InputSchema)
}

// paramHeaderKey is the annotation's key as a byte slice, for
// mayHoldParamHeader.
var paramHeaderKey = []byte("x-mcp-header")

// mayHoldParamHeader reports whether schema could hold an x-mcp-header key,
// so that a schema without one is not decoded to look for it. It is false
// only when schema names the key nowhere and holds no \u escape, which could
// spell it.
func mayHoldParamHeader(schema []byte) bool {
	return bytes.Contains(schema, paramHeaderKey) || bytes.Contains(schema, []byte(`\u`))
}

// paramHeaderKeyVisits is the most values mayHoldParamHeaderTool looks
// through: past them it answers that the schema could hold the key, and the
// schema is encoded and read as before. It bounds the walk over a schema
// built with a cycle, or with values shared so often that encoding would
// repeat them without end.
const paramHeaderKeyVisits = 1 << 20

// paramHeaderKeyDepth is the deepest mayHoldParamHeaderTool looks, as deep
// as encoding/json decodes: a value nested deeper was built in Go, and the
// schema is encoded and read as before. It bounds the walk's stack over a
// cycle, which the visits alone would let reach a frame per visit.
const paramHeaderKeyDepth = 10000

// mayHoldParamHeaderTool reports whether tool's input schema could hold an
// x-mcp-header key, without encoding it. A raw schema could: its bytes are
// looked through by mayHoldParamHeader. A structured one could only where
// the maps its keywords hold name the key, or where they hold a value of a
// type a decoded schema does not have, which is not looked into. A schema
// that cannot hold the key holds no annotation: nothing in it is checked or
// bound. It allocates nothing.
func mayHoldParamHeaderTool(tool *Tool) bool {
	if len(tool.RawInputSchema) > 0 {
		return true
	}
	schema := &tool.InputSchema
	visits := paramHeaderKeyVisits
	return mayHoldParamHeaderIn(schema.AdditionalFields, 1, &visits) || mayHoldParamHeaderIn(schema.Properties, 1, &visits) ||
		mayHoldParamHeaderIn(schema.Defs, 1, &visits) || mayHoldParamHeaderIn(schema.AdditionalProperties, 1, &visits)
}

// mayHoldParamHeaderIn reports whether value, as a decoded schema holds it,
// could hold an x-mcp-header key: a map naming it, a map or slice holding a
// value that could, a value of any other type, or a walk past *visits or
// deeper than paramHeaderKeyDepth, value standing depth levels down.
func mayHoldParamHeaderIn(value any, depth int, visits *int) bool {
	if *visits--; *visits < 0 || depth > paramHeaderKeyDepth {
		return true
	}
	switch value := value.(type) {
	case nil, string, bool, float64, json.Number:
		return false
	case map[string]any:
		for key, child := range value {
			if key == "x-mcp-header" || mayHoldParamHeaderIn(child, depth+1, visits) {
				return true
			}
		}
		return false
	case []any:
		for _, child := range value {
			if mayHoldParamHeaderIn(child, depth+1, visits) {
				return true
			}
		}
		return false
	}
	return true
}

func init() {
	paramheaders.BindingsWithin = extractParamHeaderBindingsWithin
	paramheaders.MayHold = mayHoldParamHeaderTool
}

// ExtractParamHeaderBindings returns a binding for every property in the
// tool's input schema carrying an x-mcp-header annotation, at any nesting
// depth.
func ExtractParamHeaderBindings(tool *Tool) []ParamHeaderBinding {
	return paramHeaderBindingsOf(bindableProperties(tool))
}

// extractParamHeaderBindingsWithin returns what ExtractParamHeaderBindings
// does when the bindings take at most budget bytes as a client's tool cache
// counts them (see paramHeaderCount.count), and false with no bindings when
// they would take more. It counts them before it builds any, so a tool past
// the budget costs what reading its schema costs and no more. The client
// reads every tool a server lists this way (see paramheaders.BindingsWithin).
func extractParamHeaderBindingsWithin(tool *Tool, budget int) ([]ParamHeaderBinding, bool) {
	props := bindableProperties(tool)
	c := paramHeaderCount{left: min(budget, math.MaxInt-1)}
	if !c.count(props, 0, 0) {
		return nil, false
	}
	return c.build(props), true
}

// bindableProperties returns the properties of tool's input schema that
// x-mcp-header bindings are read from, and none when the schema could hold
// no annotation or could not be read. Of a schema whose annotations are
// tolerated (see errBooleanSubschema), it clears the headers that do not
// bind (see keepBindingHeaders).
func bindableProperties(tool *Tool) map[string]headerSchemaProperty {
	if tool == nil || !mayHoldParamHeaderTool(tool) {
		return nil
	}
	schema, err := inputSchemaJSON(tool)
	if err != nil || !mayHoldParamHeader(schema) {
		return nil
	}
	_, props, err := schemaHeaderProperties(schema)
	switch {
	case errors.Is(err, errBooleanSubschema):
		keepBindingHeaders(props)
	case err != nil:
		return nil
	}
	return props
}

// keepBindingHeaders clears, in the properties of a schema whose annotations
// ValidateParamHeaderAnnotations tolerates, every header that does not bind,
// so that what is counted is what is kept. Only an annotation the validator
// would accept binds: one on a property a header can carry, whose value is a
// header-name token (Tools.md row 10), and whose header name no other such
// annotation shares, compared case-insensitively as header names are. Of two
// that share one, neither header could be checked against its own value, and
// keeping either would depend on the order the properties were walked in.
// It allocates the reads of each annotated property's types, three maps
// (each distinct header with its count, each with its lower-cased name, and
// each lower-cased name with its count), and one lower-cased copy of each
// distinct header that holds an upper-case letter (see lowerHeaderName).
func keepBindingHeaders(props map[string]headerSchemaProperty) {
	headers := map[string]int{}
	countBindingHeaders(props, headers)
	lowered := make(map[string]string, len(headers))
	names := make(map[string]int, len(headers))
	for header, n := range headers {
		lower := lowerHeaderName(header)
		lowered[header] = lower
		names[lower] += n
	}
	clearSharedHeaders(props, lowered, names)
}

// lowerHeaderName returns name as strings.ToLower does, in one pass over
// an ASCII name: one holding no upper-case letter is returned as it is, and
// one holding some is copied once: the part before its first upper-case
// letter as it is, the rest lowered through a buffer on the stack. A name
// with a byte past ASCII is left to strings.ToLower. strings.ToLower writes
// an ASCII name byte by byte, several times slower on a long header name.
func lowerHeaderName(name string) string {
	upper := -1
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= utf8.RuneSelf {
			return strings.ToLower(name)
		}
		if upper < 0 && 'A' <= c && c <= 'Z' {
			upper = i
		}
	}
	if upper < 0 {
		return name
	}
	var lower strings.Builder
	lower.Grow(len(name))
	lower.WriteString(name[:upper])
	var chunk [256]byte
	for rest := name[upper:]; len(rest) > 0; {
		n := copy(chunk[:], rest)
		for i, c := range chunk[:n] {
			if 'A' <= c && c <= 'Z' {
				chunk[i] = c + 'a' - 'A'
			}
		}
		lower.Write(chunk[:n])
		rest = rest[n:]
	}
	return lower.String()
}

// countBindingHeaders clears the headers of props the validator would not
// accept, and counts the others in headers.
func countBindingHeaders(props map[string]headerSchemaProperty, headers map[string]int) {
	for name, prop := range props {
		if prop.header != "" {
			if prop.isHeaderPrimitive() && validateHeaderToken(prop.header) == nil {
				headers[prop.header]++
			} else {
				prop.header = ""
				props[name] = prop
			}
		}
		if len(prop.Properties) > 0 {
			countBindingHeaders(prop.Properties, headers)
		}
	}
}

// clearSharedHeaders clears the headers of props whose lower-cased name,
// as lowered holds it, names counts more than once.
func clearSharedHeaders(props map[string]headerSchemaProperty, lowered map[string]string, names map[string]int) {
	for name, prop := range props {
		if prop.header != "" && names[lowered[prop.header]] > 1 {
			prop.header = ""
			props[name] = prop
		}
		if len(prop.Properties) > 0 {
			clearSharedHeaders(prop.Properties, lowered, names)
		}
	}
}

// paramHeaderBindingsOf returns the bindings of props (see
// paramHeaderWalk.collect), and nil when there are none. It counts them
// first, within no budget, to build them in slices of the size they take.
func paramHeaderBindingsOf(props map[string]headerSchemaProperty) []ParamHeaderBinding {
	c := paramHeaderCount{left: math.MaxInt - 1}
	c.count(props, 0, 0)
	return c.build(props)
}

// The sizes paramHeaderCount.count counts, as a client's tool cache does.
const (
	bindingSize     = int(unsafe.Sizeof(ParamHeaderBinding{}))
	pathElementSize = int(unsafe.Sizeof(""))
)

// paramHeaderCount is what paramHeaderWalk.collect builds of a schema's
// bindings, counted before it builds any (see count).
type paramHeaderCount struct {
	left     int // bytes of the budget left
	bindings int // bindings counted
	elements int // elements of their paths, together
	depth    int // the deepest level of properties walked
}

// count subtracts from c.left what the bindings of props, depth levels
// down, take as a client's tool cache counts them: each binding, its
// header's bytes, and each element of its path with its string header, the
// elements above props counting pathBytes. It counts the bindings, their
// path elements and the depth beside, and returns false as soon as a
// binding would take more than is left, its counts then partial. It
// allocates nothing. pathBytes is held at c.left+1 past c.left, so that no
// sum wraps on a 32-bit build; c.elements stays below the budget, as each
// element takes more than a byte of it.
func (c *paramHeaderCount) count(props map[string]headerSchemaProperty, depth, pathBytes int) bool {
	if len(props) > 0 {
		c.depth = max(c.depth, depth+1)
	}
	for name, prop := range props {
		elements := min(pathBytes+pathElementSize+len(name), c.left+1)
		if prop.header != "" {
			size := bindingSize + len(prop.header) + elements
			if size > c.left {
				return false
			}
			c.left -= size
			c.bindings++
			c.elements += depth + 1
		}
		if len(prop.Properties) > 0 && !c.count(prop.Properties, depth+1, elements) {
			return false
		}
	}
	return true
}

// build returns the bindings of props (see paramHeaderWalk.collect), and nil
// when there are none. They are built in three slices of the capacities c
// counted: the walk's place, the bindings, and the elements of every
// binding's path, each path a part of that one slice, so a binding is kept
// as long as the others are. Counts short of the bindings, from a count
// that stopped, only cost the slices growing: the bindings are the same.
func (c *paramHeaderCount) build(props map[string]headerSchemaProperty) []ParamHeaderBinding {
	if len(props) == 0 {
		return nil
	}
	walk := paramHeaderWalk{
		path:     make([]string, 0, c.depth),
		elements: make([]string, 0, c.elements),
		out:      make([]ParamHeaderBinding, 0, c.bindings),
	}
	walk.collect(props)
	if len(walk.out) == 0 {
		return nil
	}
	return walk.out
}

// paramHeaderWalk collects the bindings of a schema's properties into out
// (see collect).
type paramHeaderWalk struct {
	path     []string
	elements []string
	out      []ParamHeaderBinding
}

// collect appends to w.out a binding for every property of props with a
// header, as bindableProperties left them.
//
// w.path is the walk's place, shared by every level so that a deep schema
// costs memory linear in its size; a binding's path is a copy of it at the
// end of w.elements, which no other binding's path reaches.
func (w *paramHeaderWalk) collect(props map[string]headerSchemaProperty) {
	for name, prop := range props {
		w.path = append(w.path, name)
		if prop.header != "" {
			start := len(w.elements)
			w.elements = append(w.elements, w.path...)
			path := w.elements[start:len(w.elements):len(w.elements)]
			w.out = append(w.out, ParamHeaderBinding{Path: path, Header: prop.header})
		}
		if len(prop.Properties) > 0 {
			w.collect(prop.Properties)
		}
		w.path = w.path[:len(w.path)-1]
	}
}

// ValidateParamHeaderAnnotations checks that every x-mcp-header annotation in
// the tool's input schema is well formed: applied only to primitive types, a
// non-empty valid HTTP token, and case-insensitively unique across the whole
// schema.
//
// Servers MUST reject tool definitions that violate these constraints.
func ValidateParamHeaderAnnotations(tool *Tool) error {
	if tool == nil || !mayHoldParamHeaderTool(tool) {
		// A schema that cannot hold the key has no annotation to check.
		return nil
	}
	data, err := inputSchemaJSON(tool)
	if err != nil || !mayHoldParamHeader(data) {
		// A schema that does not encode fails every listing, and
		// registration refuses it; one without the key has no annotation.
		return nil
	}
	schema, props, err := schemaHeaderProperties(data)
	if err != nil {
		// A structurally unreadable schema is tolerated rather than rejected,
		// matching this package's existing policy for schemas that fail to
		// compile. It is not a way to smuggle bad annotations past this check:
		// the same decode failure leaves ExtractParamHeaderBindings empty, so
		// no Mcp-Param-* header is ever generated from it. A schema holding a
		// boolean subschema is tolerated too, but read: of its annotations
		// only those this check would accept bind, so no header beside it goes
		// unchecked and none is generated that a client could not send.
		return nil
	}
	var dialect schemaDialect
	if root, ok := schema.(map[string]any); ok {
		dialect = schemaDialectOf(root["$schema"])
	}
	if at := misplacedParamHeader(schema, dialect, &[]string{"#"}, true, false); at != "" {
		return fmt.Errorf("x-mcp-header at %s: only a property reached from the root through properties alone may carry it", at)
	}
	if len(props) == 0 {
		return nil
	}
	return validateParamHeadersIn(props, new([]string), make(map[string]bool))
}

// genericSchema decodes schema into maps and slices, numbers kept as
// json.Number so no number, however large, fails the decode. Anything but
// one JSON value fails it, as json.Unmarshal does.
func genericSchema(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var generic any
	if err := decoder.Decode(&generic); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("invalid JSON after the top-level value")
	}
	return generic, nil
}

// misplacedParamHeader returns the location of the first x-mcp-header in
// schema at *path, walked in dialect or in the one an embedded resource
// names (see embeddedResource), that is not on a property reached from the
// root through properties keys alone (not through items, a composition keyword, $defs or
// any other), or "" when there is none. chain says schema is reached that
// way, property that it is a property. Only schemas are searched: a keyword
// whose value holds none (see subschemaKeyword) holds data. *path holds the
// location's tokens, shared by every level and joined only when one is
// found, so that a deep schema costs memory linear in its size.
func misplacedParamHeader(schema any, dialect schemaDialect, path *[]string, chain, property bool) string {
	switch v := schema.(type) {
	case map[string]any:
		if _, ok := v["x-mcp-header"]; ok && (!chain || !property) {
			return strings.Join(*path, "/")
		}
		_, dialect = embeddedResource(v, dialect)
		for _, key := range slices.Sorted(maps.Keys(v)) {
			child := v[key]
			switch kind := subschemaKeyword(key, dialect); {
			case key == "properties":
				if properties, ok := child.(map[string]any); ok {
					for _, name := range slices.Sorted(maps.Keys(properties)) {
						*path = append(*path, key, name)
						if at := misplacedParamHeader(properties[name], dialect, path, chain, true); at != "" {
							return at
						}
						*path = (*path)[:len(*path)-2]
					}
				}
			case kind == namedSubschemas:
				if schemas, ok := child.(map[string]any); ok {
					for _, name := range slices.Sorted(maps.Keys(schemas)) {
						*path = append(*path, key, name)
						if at := misplacedParamHeader(schemas[name], dialect, path, false, false); at != "" {
							return at
						}
						*path = (*path)[:len(*path)-2]
					}
				}
			case kind == subschemas:
				*path = append(*path, key)
				if at := misplacedParamHeader(child, dialect, path, false, false); at != "" {
					return at
				}
				*path = (*path)[:len(*path)-1]
			}
		}
	case []any:
		for i, child := range v {
			*path = append(*path, strconv.Itoa(i))
			if at := misplacedParamHeader(child, dialect, path, false, false); at != "" {
				return at
			}
			*path = (*path)[:len(*path)-1]
		}
	}
	return ""
}

// validateParamHeadersIn checks the annotations of props, at *path, against
// the header names seen so far. *path is shared by every level, and a
// property's path spelled only when an error names it, so that a deep schema
// costs memory linear in its size.
func validateParamHeadersIn(props map[string]headerSchemaProperty, path *[]string, seen map[string]bool) error {
	for name, prop := range props {
		*path = append(*path, name)
		if prop.XMCPHeader != nil {
			if !prop.isHeaderPrimitive() {
				return fmt.Errorf(
					"property %q: x-mcp-header can only be applied to primitive types (integer, string, boolean), got %s",
					dottedPath(*path), describeSchemaType(prop))
			}
			var header string
			if err := json.Unmarshal(prop.XMCPHeader, &header); err != nil || header == "" {
				return fmt.Errorf("property %q: x-mcp-header must be a non-empty string", dottedPath(*path))
			}
			if err := validateHeaderToken(header); err != nil {
				return fmt.Errorf("property %q: %w", dottedPath(*path), err)
			}
			lower := strings.ToLower(header)
			if seen[lower] {
				return fmt.Errorf("property %q: duplicate x-mcp-header value %q (case-insensitive)", dottedPath(*path), header)
			}
			seen[lower] = true
		}
		if len(prop.Properties) > 0 {
			if err := validateParamHeadersIn(prop.Properties, path, seen); err != nil {
				return err
			}
		}
		*path = (*path)[:len(*path)-1]
	}
	return nil
}

// dottedPath spells a property's path as an error names it: its names joined
// by dots, where a name is joined to the names before it only when they spell
// something, so empty names before the first other one add no dots.
func dottedPath(path []string) string {
	for len(path) > 0 && path[0] == "" {
		path = path[1:]
	}
	return strings.Join(path, ".")
}

// describeSchemaType renders a property's declared type for an error message.
func describeSchemaType(prop headerSchemaProperty) string {
	names := prop.typeNames()
	if len(names) == 0 {
		if len(prop.Type) == 0 {
			return "no declared type"
		}
		return string(prop.Type)
	}
	if len(names) == 1 {
		return strconv.Quote(names[0])
	}
	return "[" + strings.Join(names, ", ") + "]"
}

// validateHeaderToken checks that name matches the HTTP field-name token
// syntax (1*tchar).
func validateHeaderToken(name string) error {
	if name == "" {
		return errors.New("x-mcp-header value must be a non-empty string")
	}
	for _, c := range name {
		if !isTChar(c) {
			return fmt.Errorf("x-mcp-header value %q contains invalid character %q", name, c)
		}
	}
	return nil
}

// isTChar reports whether c is a valid HTTP token character:
//
//	tchar = "!" / "#" / "$" / "%" / "&" / "'" / "*" / "+" / "-" / "." /
//	        "^" / "_" / "`" / "|" / "~" / DIGIT / ALPHA
func isTChar(c rune) bool {
	switch {
	case c >= '0' && c <= '9', c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z':
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

// lookupArgument navigates an arguments object along a property-name path and
// returns the raw JSON value found there.
func lookupArgument(args map[string]json.RawMessage, path []string) (json.RawMessage, bool) {
	if len(path) == 0 {
		return nil, false
	}
	current, ok := args[path[0]]
	if !ok {
		return nil, false
	}
	for _, part := range path[1:] {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(current, &obj); err != nil {
			return nil, false
		}
		current, ok = obj[part]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

// GenerateParamHeaders returns the Mcp-Param-* headers a client must mirror
// onto a tools/call request, derived from the tool's x-mcp-header annotations
// and the raw params of the call.
func GenerateParamHeaders(tool *Tool, params json.RawMessage) map[string]string {
	return GenerateParamHeadersWithBindings(ExtractParamHeaderBindings(tool), params)
}

// GenerateParamHeadersWithBindings is [GenerateParamHeaders] with the tool's
// bindings already extracted by [ExtractParamHeaderBindings], so that a
// client calling a tool many times reads its schema once. The bindings are
// only read.
func GenerateParamHeadersWithBindings(bindings []ParamHeaderBinding, params json.RawMessage) map[string]string {
	if len(bindings) == 0 {
		return nil
	}
	args, ok := rawCallArguments(params)
	if !ok {
		return nil
	}

	headers := make(map[string]string, len(bindings))
	for _, binding := range bindings {
		raw, ok := lookupArgument(args, binding.Path)
		if !ok || string(raw) == "null" {
			continue
		}
		value := unmarshalHeaderPrimitive(raw)
		if value == nil {
			continue
		}
		encoded, ok := EncodeHeaderValue(value)
		if !ok {
			continue
		}
		headers[binding.HeaderName()] = encoded
	}
	if len(headers) == 0 {
		return nil
	}
	return headers
}

// ValidateParamHeaders checks that every Mcp-Param-* header on a tools/call
// request agrees with the corresponding argument in the request body.
//
// getHeader returns the value of a header, or "" when absent. That cannot tell
// a header sent with an empty value from a missing one, so an empty string
// argument is always reported as a missing header. Use
// [ValidateParamHeadersLookup] when header presence is known.
func ValidateParamHeaders(getHeader func(string) string, tool *Tool, params json.RawMessage) error {
	return ValidateParamHeadersLookup(func(name string) (string, bool) {
		value := getHeader(name)
		return value, value != ""
	}, tool, params)
}

// ValidateParamHeadersLookup is like [ValidateParamHeaders], but lookupHeader
// also reports whether the header is present at all. An empty string argument
// is sent as a header with an empty value, and it matches only when that
// header is present. For an absent or null argument only a header with a
// value is a mismatch, as in ValidateParamHeaders.
func ValidateParamHeadersLookup(lookupHeader func(string) (string, bool), tool *Tool, params json.RawMessage) error {
	return ValidateParamHeadersWithBindings(lookupHeader, ExtractParamHeaderBindings(tool), params)
}

// ValidateParamHeadersWithBindings is [ValidateParamHeadersLookup] for bindings
// already extracted with ExtractParamHeaderBindings, so a server that
// registers a tool once can validate every call against it without
// re-reading the schema.
func ValidateParamHeadersWithBindings(lookupHeader func(string) (string, bool), bindings []ParamHeaderBinding, params json.RawMessage) error {
	if len(bindings) == 0 {
		return nil
	}
	// Params without an arguments object hold no bound value: a header with
	// a value is a mismatch there as beside an object that lacks it.
	args, _ := rawCallArguments(params)

	for _, binding := range bindings {
		name := binding.HeaderName()
		headerValue, headerPresent := lookupHeader(name)
		raw, exists := lookupArgument(args, binding.Path)

		if !exists || string(raw) == "null" {
			if headerValue != "" {
				return HeaderMismatchError{
					Header: name,
					Reason: fmt.Sprintf("unexpected header for absent or null parameter %q", strings.Join(binding.Path, ".")),
				}
			}
			continue
		}

		if !headerPresent {
			return HeaderMismatchError{
				Header: name,
				Reason: fmt.Sprintf("missing header for parameter %q", strings.Join(binding.Path, ".")),
			}
		}

		if !headervalue.IsPlain(headerValue) {
			return HeaderMismatchError{Header: name, Reason: "invalid characters"}
		}
		decoded, ok := DecodeHeaderValue(headerValue)
		if !ok {
			return HeaderMismatchError{Header: name, Reason: "invalid Base64 encoding"}
		}

		bodyValue := unmarshalHeaderPrimitive(raw)
		if bodyValue == nil {
			return HeaderMismatchError{
				Header: name,
				Reason: fmt.Sprintf("body parameter %q is not a primitive type", strings.Join(binding.Path, ".")),
			}
		}

		if !headerPrimitiveEqual(decoded, bodyValue) {
			return HeaderMismatchError{
				Header: name,
				Reason: fmt.Sprintf("header value %q does not match body value", headerValue),
			}
		}
	}
	return nil
}

// ValidateStandardHeaders checks the Mcp-Method and Mcp-Name headers against
// the method and params of the request body, per SEP-2243.
//
// It is a no-op for protocol versions earlier than 2026-07-28, which did not
// define these headers. getHeader returns the value of a header, or "" when
// absent.
func ValidateStandardHeaders(getHeader func(string) string, protocolVersion string, method MCPMethod, params json.RawMessage) error {
	return ValidateStandardHeadersWithName(getHeader, protocolVersion, method, func() (string, bool) {
		return ExtractHeaderName(method, params)
	})
}

// ValidateStandardHeadersWithName is [ValidateStandardHeaders] for a body
// already read: bodyName reports what [ExtractHeaderName] would find in its
// params, and is called only when the method carries a name.
func ValidateStandardHeadersWithName(getHeader func(string) string, protocolVersion string, method MCPMethod, bodyName func() (string, bool)) error {
	if !RequiresStandardHeaders(protocolVersion) {
		return nil
	}

	headerMethod := getHeader(HeaderMethod)
	if headerMethod == "" {
		return HeaderMismatchError{Header: HeaderMethod, Reason: "missing required header"}
	}
	if headerMethod != string(method) {
		return HeaderMismatchError{
			Header: HeaderMethod,
			Reason: fmt.Sprintf("header value %q does not match body value %q", headerMethod, method),
		}
	}

	if !MethodRequiresNameHeader(method) {
		return nil
	}

	headerName := getHeader(HeaderName)
	if headerName == "" {
		return HeaderMismatchError{
			Header: HeaderName,
			Reason: fmt.Sprintf("missing required header for method %q", method),
		}
	}
	if !headervalue.IsPlain(headerName) {
		return HeaderMismatchError{Header: HeaderName, Reason: "invalid characters"}
	}
	decoded, ok := DecodeHeaderValue(headerName)
	if !ok {
		return HeaderMismatchError{Header: HeaderName, Reason: "invalid Base64 encoding"}
	}
	name, ok := bodyName()
	if !ok {
		return HeaderMismatchError{
			Header: HeaderName,
			Reason: fmt.Sprintf("failed to extract name from parameters for method %q", method),
		}
	}
	if decoded != name {
		if methodNamesATask(method) {
			return HeaderMismatchError{
				Header: HeaderName,
				Reason: "header value does not match the task id in the body",
			}
		}
		return HeaderMismatchError{
			Header: HeaderName,
			Reason: fmt.Sprintf("header value %q does not match body value %q", decoded, name),
		}
	}
	return nil
}

// StandardHeaders returns the standard MCP headers a client must set on a
// Streamable HTTP POST request carrying the given method and params.
//
// It returns nil for protocol versions earlier than 2026-07-28.
func StandardHeaders(protocolVersion string, method MCPMethod, params json.RawMessage) map[string]string {
	if !RequiresStandardHeaders(protocolVersion) {
		return nil
	}
	headers := map[string]string{HeaderMethod: string(method)}
	if name, ok := ExtractHeaderName(method, params); ok {
		if encoded, ok := EncodeHeaderValue(name); ok {
			headers[HeaderName] = encoded
		}
	}
	return headers
}

// rawCallArguments extracts the raw arguments object from tools/call params.
func rawCallArguments(params json.RawMessage) (map[string]json.RawMessage, bool) {
	var raw struct {
		Arguments map[string]json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &raw); err != nil || raw.Arguments == nil {
		return nil, false
	}
	return raw.Arguments, true
}
