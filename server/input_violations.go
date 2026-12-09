package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// InputValidationFailure is what input validation found wrong with a call's
// arguments, as an input validation handler sees it: a bounded list of
// violations and what the bounds left out. It is built within fixed budgets
// whatever the request and the schema hold: at most 10 violations, 16 KiB and
// 512 values written in previews. The budgets count the bytes of the field
// values, each string's bytes and each number's decimal digits; their JSON
// encoding may take more where characters are escaped. The note a Message of
// a number judged as its float64 ends with counts against none, so that it
// never leaves a violation or an entry out: with notes the field values take
// at most 21 KiB.
type InputValidationFailure struct {
	// Violations holds at most 10 violations, the least first: by their
	// pointer's segments in byte order, then their schema location, then
	// their keyword. A violation whose pointer is unknown comes after every
	// other.
	Violations []InputViolation
	// Omitted counts the violations left out. It is exact unless Incomplete,
	// or the failure is of both the bytes a middleware left and the map
	// beside them (CallArguments.Effective), where a violation both give
	// that the list leaves out may count twice.
	Omitted int
	// Incomplete reports that validation stopped early, so Omitted is a lower
	// bound: the arguments were refused before the validator read them.
	Incomplete bool
	// Cut reports that a budget shortened a field or left an entry out.
	Cut bool
}

// InputViolation is one way a call's arguments fail the tool's input schema.
// Each string is at most 256 bytes, cut on a UTF-8 boundary, but Message;
// each list holds at most 20 entries, and the field values take at most 2 KiB,
// and Message's float note under 512 bytes more, though their JSON encoding
// may take more where characters are escaped. A
// preview is JSON text; a cut preview is a prefix of it, not JSON.
type InputViolation struct {
	// Pointer is an RFC 6901 JSON Pointer into the arguments validation
	// checked, "" for the root.
	Pointer string
	// PointerUnknown reports that the library gives no pointer that holds and
	// none can be derived exactly; Pointer is then "".
	PointerUnknown bool
	// Keyword names what failed: a schema keyword such as "type", "required"
	// or "maximum", "false" for a false schema, "unevaluatedProperties" for a
	// member its false refused, "refCycle" or "invalidJsonValue" for a failure
	// of the validator itself, or, for arguments refused before the validator
	// read them, "numberOutOfRange", "nestedTooDeep", "tooManyValues" or
	// "unencodable".
	Keyword string
	// SchemaLocation is an RFC 6901 JSON Pointer into the tool's input schema
	// to the failing keyword, such as "/properties/x/anyOf/1/type"; under a
	// $ref it points into the referenced schema.
	SchemaLocation string
	// Property is the property name the failure is about: the name a
	// propertyNames subschema failed, the member unevaluatedProperties
	// refused, or the property a keyword such as dependentRequired names.
	Property string
	// Expected is the schema's side.
	Expected ViolationExpected
	// Actual is the arguments' side, read from the arguments at Pointer.
	Actual ViolationActual
	// Message is FlexMCP's English line for the violation, as the default
	// refusal writes it: at most 512 bytes and a "...".
	Message string
	// Cut reports that a budget shortened a field or left an entry out.
	Cut bool
}

// ViolationExpected is what the schema asks for. A keyword sets the fields it
// has and leaves the rest zero.
type ViolationExpected struct {
	// Types are the JSON types the schema allows, integer included.
	Types []string
	// Names are the property names the schema requires.
	Names []string
	// Values are previews of the values the schema allows, the first of an
	// enum's or a const's.
	Values []string
	// Bound is the numeric bound a number failed.
	Bound *ViolationBound
	// Limit is the count the schema sets, such as minLength's or minItems', or
	// for tooManyValues the server's cap.
	Limit *int
	// Pattern is the regular expression a string failed.
	Pattern string
	// Format is the name of the format a value failed.
	Format string
	// Indexes are the subschemas of a oneOf that both matched.
	Indexes []int
	// Omitted counts the entries the budgets left out of the side's list.
	Omitted int
}

// ViolationBound is a numeric bound of a schema, as text.
type ViolationBound struct {
	// Text is the bound: its exact decimal when it has one of at most 256
	// bytes, else the shortest form of its float64 as encoding/json writes one
	// (1e+21), +Inf or -Inf past float64's range.
	Text string
	// Exact reports that Text is the bound's exact value.
	Exact bool
}

// ViolationActual is what the arguments hold at the violation's pointer. A
// keyword sets the fields it has and leaves the rest zero.
type ViolationActual struct {
	// Kind is the value's JSON type: null, boolean, number, string, array or
	// object.
	Kind string
	// Value is a preview of the value, set for a scalar only. A number reads
	// as its literal or as the shortest form of its float64.
	Value string
	// Count is the count the schema bounds: a string's length in characters,
	// an array's items or the items that matched contains, an object's
	// properties, or the extra items additionalItems refused.
	Count *int
	// Indexes are items of the array: those that matched contains, or the two
	// that are equal.
	Indexes []int
	// Names are properties the object holds that the schema does not allow,
	// the least in byte order.
	Names []string
	// Values are previews of items of the array: the first of two equal ones.
	Values []string
	// Omitted counts the entries the budgets left out of the side's lists.
	Omitted int
}

// The budgets of a handler's view of a failure, beyond the 10 violations of
// maxValidationMessages and the 512 bytes of each message.
const (
	maxSideEntries    = 20
	maxViolationText  = 256
	maxViolationBytes = 2 << 10
	maxFailureBytes   = 16 << 10
	maxFailureNodes   = 512
)

// inputInvalid is a call's arguments failing input validation. It answers the
// text the default refusal writes, and keeps what a handler's view of the
// failure is projected from (projectFailure): the failure validation returned,
// the instance it read and the schema it read it against, compiled at
// resourceURL. unencodable marks arguments that could not be read for
// validation, cause then being the reason. also, when set, is a second
// failure of the same call against the same schema, whose violations the
// text and the handler's view hold too (projectUnion): the map the getters
// read beside the bytes a call binds.
type inputInvalid struct {
	cause       error
	instance    any
	resourceURL string
	schema      *cachedToolSchema
	text        string
	unencodable bool
	also        *inputInvalid
	// joined says text holds also's reasons too.
	joined bool
	// sent, set on a failure of the second pass, is the arguments as sent,
	// instance holding the float64 each number is judged as there
	// (floatArguments): a line names the number and its float64
	// (floatNote).
	sent any
	// notes holds the note of each place of the failure once worked out,
	// for the text and the handler's view alike.
	notes []placeNote
}

// placeNote is the note of the lines of a failure of the second pass at
// at: for uniqueItems, of the lines naming duplicates, else of every line
// but a type's.
type placeNote struct {
	at         []string
	unique     bool
	duplicates [2]int
	note       string
}

// minFloatNote is the length of the shortest note floatNote writes.
const minFloatNote = len(" (sent 0, judged as the float64 0)")

// Error returns the text of the default refusal, built on its first read: a
// handler that answers the failure itself never needs it. The text is never
// empty, and e stays with the goroutine that handles the call, since a handler
// is given what projectFailure makes of e, never e.
func (e *inputInvalid) Error() string {
	if e.text == "" && e.sent != nil {
		reasons, rest := e.reasons()
		e.text = reasonsText(reasonLines(reasons), rest)
	}
	if e.text == "" {
		e.text = validationText(e.cause)
	}
	if e.also != nil && !e.joined {
		e.text, e.joined = e.joinedText(), true
	}
	return e.text
}

// joinedText is the text of a refusal for e and e.also, two failures of one
// call: e's reasons, then each of also's that gives no violation e gives
// (reason.sameAs), at most maxValidationMessages, and how many more there
// are, under one prefix.
func (e *inputInvalid) joinedText() string {
	var kept []reason
	rest := 0
	for _, part := range [...]*inputInvalid{e, e.also} {
		given, more := part.reasons()
		rest += more
		for i := range given {
			r := &given[i]
			switch {
			case r.givenIn(kept):
			case len(kept) == maxValidationMessages:
				rest++
			default:
				kept = append(kept, *r)
			}
		}
	}
	return reasonsText(reasonLines(kept), rest)
}

// reason is a line of a failure's text, and site the leaf of the
// validator's error tree it is of, placed as projection.walk places a
// violation, under the failure; the site's node is nil for a failure
// refused before the validator ran.
type reason struct {
	line string
	site violationSite
}

// givenIn reports whether a reason of kept gives the violation r gives
// (sameAs).
func (r *reason) givenIn(kept []reason) bool {
	for i := range kept {
		if r.sameAs(&kept[i]) {
			return true
		}
	}
	return false
}

// sameAs reports whether r and o, reasons of a call's two failures, give
// one violation, as projectUnion lists it once (projection.sameViolation),
// whatever the reasons' lines show of it or their notes say. A reason
// without a leaf is the same as one with its line; two reasons of one
// failure are never the same.
func (r *reason) sameAs(o *reason) bool {
	if r.site.inv == o.site.inv {
		return false
	}
	if r.site.node == nil || o.site.node == nil {
		return r.line == o.line
	}
	p := projection{inv: r.site.inv}
	return p.sameViolation(&r.site, &o.site)
}

// reasonLines are the lines of reasons.
func reasonLines(reasons []reason) []string {
	lines := make([]string, len(reasons))
	for i, r := range reasons {
		lines[i] = r.line
	}
	return lines
}

// reasons are the reasons e's own text gives and how many it leaves out.
// Arguments that could not be encoded give their text as a reason at the
// root, so that a text joining it to another failure's reasons has one
// prefix.
func (e *inputInvalid) reasons() (reasons []reason, rest int) {
	if e.unencodable {
		return []reason{{line: "<root>: " + e.text, site: violationSite{inv: e}}}, 0
	}
	if verr, ok := errors.AsType[*jsonschema.ValidationError](e.cause); ok {
		rest = e.leafReasons(verr, nil, nil, &reasons)
		if len(reasons) > 0 {
			return reasons, rest
		}
	}
	lines, rest, _ := validationReasons(e.cause)
	for _, line := range lines {
		reasons = append(reasons, reason{line: line, site: violationSite{inv: e}})
	}
	return reasons, rest
}

// leafReasons appends to out the reasons of the leaves under node, as
// collectValidationMessages writes their lines, the first
// maxValidationMessages of them, and returns how many it left out. chain is
// node's ancestors and names the propertyNames node it is under, nil for
// none, as projection.walk reads them.
func (e *inputInvalid) leafReasons(node *jsonschema.ValidationError, chain []*jsonschema.ValidationError, names *namesPlace, out *[]reason) int {
	if k, ok := node.ErrorKind.(*kind.PropertyNames); ok {
		pointer, known := propertyNamesPointer(chain, node, e.instance, e.resourceURL)
		names = &namesPlace{property: k.Property, pointer: pointer, known: known}
	}
	if len(node.Causes) == 0 {
		if len(*out) >= maxValidationMessages {
			return 1
		}
		site := violationSite{node: node, inv: e, names: names, referenced: referencedBy(chain, node)}
		*out = append(*out, reason{line: e.leafLine(node), site: site})
		return 0
	}
	rest := 0
	chain = append(chain, node)
	for _, cause := range node.Causes {
		rest += e.leafReasons(cause, chain, names, out)
	}
	return rest
}

// leafLine is the line of leaf, a leaf of e's failure, as formatLeafMessage
// writes it, with its note on a failure of the second pass.
func (e *inputInvalid) leafLine(leaf *jsonschema.ValidationError) string {
	if e.sent == nil {
		return formatLeafMessage(leaf)
	}
	return cappedValidationLine(leaf.InstanceLocation, func(w *cappedWriter) { e.leafText(leaf, w) })
}

// leafText writes the reason of leaf, a node of e's failure, as kindText
// does, and on a failure of the second pass its note (floatNote), whole,
// when the line has room for it after the whole pointer and the reason,
// and returns the note's length, 0 for none.
func (e *inputInvalid) leafText(leaf *jsonschema.ValidationError, w *cappedWriter) int {
	kindText(leaf.ErrorKind, w)
	if e.sent == nil || w.Cut() || !noteFits(leaf.InstanceLocation, len(w.buf), minFloatNote) {
		return 0
	}
	note := e.note(leaf)
	if note == "" || !noteFits(leaf.InstanceLocation, len(w.buf), len(note)) {
		return 0
	}
	w.WriteString(note)
	return len(note)
}

// noteFits reports whether a line at at whose reason takes reason bytes has
// room for a note of note bytes with its pointer whole (validationLine).
func noteFits(at []string, reason, note int) bool {
	room := maxValidationMessageBytes - len(": ") - reason - note
	return room >= 0 && !pointerLonger(at, room)
}

// note is the note of leaf, worked out once for its place, and for
// uniqueItems the duplicates it names; a type's failure has none.
func (e *inputInvalid) note(leaf *jsonschema.ValidationError) string {
	key := placeNote{at: leaf.InstanceLocation}
	switch k := leaf.ErrorKind.(type) {
	case *kind.Type:
		// The float64 is a number as its literal is: it changed no type.
		return ""
	case *kind.UniqueItems:
		key.unique, key.duplicates = true, k.Duplicates
	}
	for _, known := range e.notes {
		if known.unique == key.unique && known.duplicates == key.duplicates && slices.Equal(known.at, key.at) {
			return known.note
		}
	}
	key.note = floatNote(e.sent, e.instance, leaf)
	e.notes = append(e.notes, key)
	return key.note
}

// Unwrap returns the failure validation returned.
func (e *inputInvalid) Unwrap() error { return e.cause }

// invalidInput is instance failing schema: cause is the validator's error or
// a pre-check's refusal.
func invalidInput(schema *cachedToolSchema, instance any, cause error) *inputInvalid {
	return &inputInvalid{
		cause:       cause,
		instance:    instance,
		resourceURL: strings.TrimSuffix(schema.compiled.Location, "#"),
		schema:      schema,
	}
}

// validationText is the text of cause as formatValidationError renders it.
func validationText(cause error) string {
	text, _ := formatValidationText(cause)
	return text
}

// unencodableInput is arguments that could not be read for validation
// against schema, such as in-process ones json.Marshal refuses.
func unencodableInput(schema *cachedToolSchema, err error) *inputInvalid {
	return &inputInvalid{
		cause:       err,
		resourceURL: strings.TrimSuffix(schema.compiled.Location, "#"),
		schema:      schema,
		text:        "invalid arguments: " + err.Error(),
		unencodable: true,
	}
}

// projectFailure is inv as an input validation handler sees it: the
// violations, ordered, within the budgets.
func projectFailure(inv *inputInvalid) InputValidationFailure {
	if inv.also != nil {
		return projectUnion(inv)
	}
	p := &projection{inv: inv}
	if f, sides, ok := preCheckPart(inv); ok {
		return p.preCheck(f, sides)
	}
	if verr, ok := errors.AsType[*jsonschema.ValidationError](inv.cause); ok {
		return p.tree(verr)
	}
	// No validation answers another failure: nothing is listed.
	return InputValidationFailure{Incomplete: true}
}

// projectUnion is projectFailure of inv and inv.also, two failures of one
// call against one schema: the violations of both in one list, the least
// first, within one list's budgets. A violation of the second that the list
// holds of the first, at the same place with an equal value, numbers equal
// by value, is listed once; one past the list may count twice in Omitted. A
// violation refused before the validator ran comes first, and the failure is
// then Incomplete, as it is when either is a failure no validation answers.
func projectUnion(inv *inputInvalid) InputValidationFailure {
	p := &projection{inv: inv}
	b := newFailureBuilder()
	listed := 0
	for i, part := range [...]*inputInvalid{inv, inv.also} {
		if f, sides, ok := preCheckPart(part); ok {
			b.add(f, sides)
			listed++
			b.failure.Incomplete = true
			continue
		}
		verr, ok := errors.AsType[*jsonschema.ValidationError](part.cause)
		if !ok {
			b.failure.Incomplete = true
			continue
		}
		p.inv, p.second = part, i == 1
		p.walk(verr, nil)
	}
	p.inv = inv
	added := 0
	for i := range p.kept {
		if listed+added == maxValidationMessages {
			break
		}
		site := &p.kept[i]
		b.add(p.fixed(site), func(w *violationWriter) { p.sides(w, site) })
		added++
	}
	b.failure.Omitted += p.total - added
	b.failure.Cut = b.failure.Cut || b.failure.Omitted > 0
	return b.failure
}

// preCheckPart is the one violation of inv, its fixed part and the sides it
// writes, when its arguments were refused before the validator read them,
// and whether they were.
func preCheckPart(inv *inputInvalid) (fixedPart, func(w *violationWriter), bool) {
	if inv.unencodable {
		message, cut := inv.text, false
		if len(message) > maxValidationMessageBytes {
			message, cut = cutAtRune(message, maxValidationMessageBytes)+"...", true
		}
		return fixedPart{keyword: "unencodable", message: message, cut: cut}, nil, true
	}
	if outOfRange, ok := errors.AsType[*numberOutOfRange](inv.cause); ok {
		f, sides := numberOutOfRangePart(inv, outOfRange)
		return f, sides, true
	}
	if tooDeep, ok := errors.AsType[*nestedTooDeep](inv.cause); ok {
		f := fixedAt(tooDeep.at, "nestedTooDeep", func(w *cappedWriter) {
			w.WriteString("value is nested deeper than " + strconv.Itoa(maxArgumentDepth) + " levels")
		})
		return f, func(w *violationWriter) {
			w.str(&w.v.Actual.Kind, instanceKind(valueAt(inv.instance, tooDeep.at)))
		}, true
	}
	if tooMany, ok := errors.AsType[*tooManyValues](inv.cause); ok {
		f := fixedAt(nil, "tooManyValues", func(w *cappedWriter) { w.WriteString(tooMany.reason()) })
		return f, func(w *violationWriter) {
			w.number(&w.v.Expected.Limit, tooMany.limit)
			w.str(&w.v.Actual.Kind, instanceKind(inv.instance))
		}, true
	}
	return fixedPart{}, nil, false
}

// projection selects the violations of a failure and builds their list.
type projection struct {
	inv *inputInvalid
	// kept holds the least violations found so far, at most
	// maxValidationMessages, the least first; total counts them all.
	kept  []violationSite
	total int
	// chain is the walk's stack: the nodes from the root to the parent of the
	// node it visits. What a site keeps of it is copied out of it.
	chain []*jsonschema.ValidationError
	// locations indexes a schema holding draft 4 by location; draft4 builds it,
	// at most once.
	locations map[string]*jsonschema.Schema
	// second marks projectUnion's walk of its second failure, whose site
	// that is a kept site of the first's, with the same value, is not
	// added (sameViolation).
	second bool
}

// violationSite is a node of the validator's error tree that is one
// violation, with what its ancestors tell of it, and its sort key once read.
type violationSite struct {
	node *jsonschema.ValidationError
	// inv is the failure the node is of, whose instance its sides read.
	inv *inputInvalid
	// names is the propertyNames node the violation is under, nil for none:
	// the node validated a property's name, not a value of the arguments.
	names *namesPlace
	// referenced marks a node whose schema a reference named: that schema
	// validated the referring schema's value, whatever place it sits in.
	referenced bool

	keyed    bool
	keyword  string
	property string
	// tokens is the place of the keyword within its schema (keywordTokens).
	tokens []string
}

// namesPlace is a propertyNames node a violation is under: the property name
// it validated, and the place of the object holding it when that is known.
type namesPlace struct {
	property string
	pointer  []string
	known    bool
}

// unknown reports whether the site's pointer is unknown.
func (s *violationSite) unknown() bool { return s.names != nil && !s.names.known }

// at is the site's place in the arguments: under propertyNames the object
// whose property name failed, else the node's own.
func (s *violationSite) at() []string {
	if s.names != nil {
		return s.names.pointer
	}
	return s.node.InstanceLocation
}

// numberOutOfRangePart is the violation of a number of inv refused before
// the validator read it.
func numberOutOfRangePart(inv *inputInvalid, e *numberOutOfRange) (fixedPart, func(w *violationWriter)) {
	literal, cut := e.literal, false
	if len(literal) > maxShownNumber {
		literal, cut = literal[:maxShownNumber], true
	}
	f := fixedAt(e.at, "numberOutOfRange", func(w *cappedWriter) {
		w.WriteString("number ")
		w.WriteString(literal)
		if cut {
			w.WriteString("...")
		}
		w.WriteString(" is out of range")
	})
	return f, func(w *violationWriter) {
		w.str(&w.v.Actual.Kind, instanceKind(valueAt(inv.instance, e.at)))
		w.str(&w.v.Actual.Value, strings.Clone(literal))
		w.cut = w.cut || cut
	}
}

// preCheck is the failure of arguments refused before the validator ran: one
// violation, and Incomplete.
func (p *projection) preCheck(f fixedPart, sides func(w *violationWriter)) InputValidationFailure {
	b := newFailureBuilder()
	b.add(f, sides)
	b.failure.Incomplete = true
	return b.failure
}

// tree projects the validator's error tree: the least violations, each
// within the budgets, and the count of the rest.
func (p *projection) tree(verr *jsonschema.ValidationError) InputValidationFailure {
	p.walk(verr, nil)
	b := newFailureBuilder()
	b.failure.Violations = make([]InputViolation, 0, len(p.kept))
	for i := range p.kept {
		site := &p.kept[i]
		b.add(p.fixed(site), func(w *violationWriter) { p.sides(w, site) })
	}
	b.failure.Omitted += p.total - len(p.kept)
	b.failure.Cut = b.failure.Cut || b.failure.Omitted > 0
	return b.failure
}

// walk visits node and the nodes under it once, adding each violation it
// finds. p.chain is the context a violation under propertyNames is placed
// from (propertyNamesPointer); names is the propertyNames node node is under,
// nil for none.
//
// A node without causes is a violation, whatever its kind; so is a oneOf that
// matched twice. A node with causes adds its causes, but a contains,
// minContains or maxContains node is one violation: its causes say why items
// did not count, not what the call got wrong.
func (p *projection) walk(node *jsonschema.ValidationError, names *namesPlace) {
	switch k := node.ErrorKind.(type) {
	case *kind.Contains, *kind.MinContains, *kind.MaxContains:
		p.add(violationSite{node: node, inv: p.inv, names: names})
		return
	case *kind.PropertyNames:
		pointer, known := propertyNamesPointer(p.chain, node, p.inv.instance, p.inv.resourceURL)
		names = &namesPlace{property: k.Property, pointer: pointer, known: known}
	}
	if len(node.Causes) == 0 {
		p.add(violationSite{node: node, inv: p.inv, names: names, referenced: referencedBy(p.chain, node)})
		return
	}
	p.chain = append(p.chain, node)
	for _, cause := range node.Causes {
		p.walk(cause, names)
	}
	p.chain = p.chain[:len(p.chain)-1]
}

// referencedBy reports whether the last of chain, node's parent, is a
// reference to node's own schema.
func referencedBy(chain []*jsonschema.ValidationError, node *jsonschema.ValidationError) bool {
	if len(chain) == 0 {
		return false
	}
	reference, ok := chain[len(chain)-1].ErrorKind.(*kind.Reference)
	return ok && reference.URL == node.SchemaURL
}

// add counts s and keeps it if it is among the least so far: a bounded
// selection, so the walk keeps at most maxValidationMessages sites.
func (p *projection) add(s violationSite) {
	if p.second {
		for i := range p.kept {
			if p.sameViolation(&s, &p.kept[i]) {
				return
			}
		}
	}
	p.total++
	n := len(p.kept)
	if n == maxValidationMessages && p.compare(&s, &p.kept[n-1]) >= 0 {
		return
	}
	lo, hi := 0, n
	for lo < hi {
		if mid := int(uint(lo+hi) >> 1); p.compare(&s, &p.kept[mid]) < 0 {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	if p.kept == nil {
		p.kept = make([]violationSite, 0, maxValidationMessages)
	}
	if n == maxValidationMessages {
		p.kept = p.kept[:n-1]
	}
	p.kept = slices.Insert(p.kept, lo, s)
}

// sameViolation reports whether s, a site of projectUnion's second failure,
// is k, a site of its first: the same place, schema location, keyword and
// property, and a value there equal to k's, numbers compared by value, as
// the validator compares them, however each was written.
func (p *projection) sameViolation(s, k *violationSite) bool {
	if k.inv == s.inv || p.compare(s, k) != 0 {
		return false
	}
	return sameValue(siteValue(s), siteValue(k))
}

// siteValue is the value at s's place: under propertyNames the property
// name that failed.
func siteValue(s *violationSite) any {
	if s.names != nil {
		return s.names.property
	}
	return valueAt(s.inv.instance, s.node.InstanceLocation)
}

// sameValue reports whether a and b are equal values: objects with the same
// members, arrays item by item, numbers by value however each was written.
// It stops at the first difference and encodes nothing it can compare.
func sameValue(a, b any) bool {
	switch a := a.(type) {
	case map[string]any:
		b, ok := b.(map[string]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for name, item := range a {
			other, ok := b[name]
			if !ok || !sameValue(item, other) {
				return false
			}
		}
		return true
	case []any:
		b, ok := b.([]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !sameValue(a[i], b[i]) {
				return false
			}
		}
		return true
	case string:
		b, ok := b.(string)
		return ok && a == b
	case bool:
		b, ok := b.(bool)
		return ok && a == b
	case nil:
		return b == nil
	}
	x, xNumber, ok := leafLiteral(a)
	if !ok {
		return false
	}
	y, yNumber, ok := leafLiteral(b)
	if !ok || xNumber != yNumber {
		return false
	}
	if xNumber {
		return sameNumber(x, y)
	}
	return x == y
}

// leafLiteral is v written as JSON, for a value sameValue has no case of,
// and whether that is a number; ok is false for a value sameValue has a case
// of, or one that does not encode.
func leafLiteral(v any) (literal string, number, ok bool) {
	switch v := v.(type) {
	case json.Number:
		return string(v), true, true
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64), true, true
	case map[string]any, []any, string, bool, nil:
		return "", false, false
	}
	encoded, err := json.Marshal(v)
	if err != nil || len(encoded) == 0 {
		return "", false, false
	}
	return string(encoded), encoded[0] == '-' || encoded[0] >= '0' && encoded[0] <= '9', true
}

// sameNumber reports whether the number literals x and y are one value: the
// same text, else the same decimal, read in place (sameDecimal); a literal
// that is not a short decimal is read as an exact fraction.
func sameNumber(x, y string) bool {
	if x == y {
		return true
	}
	if shortDecimal(x) && shortDecimal(y) {
		return sameDecimal(decimalOf(x), decimalOf(y))
	}
	var rx, ry big.Rat
	if _, ok := rx.SetString(x); !ok {
		return false
	}
	if _, ok := ry.SetString(y); !ok {
		return false
	}
	return rx.Cmp(&ry) == 0
}

// shortDecimal reports whether s is a number as JSON writes it, or as
// strconv's 'e' and 'g' formats do, with an exponent of at most six digits,
// which decimalOf reads exactly.
func shortDecimal(s string) bool {
	s = strings.TrimPrefix(s, "-")
	digits := func() int {
		i := 0
		for i < len(s) && '0' <= s[i] && s[i] <= '9' {
			i++
		}
		s = s[i:]
		return i
	}
	if digits() == 0 {
		return false
	}
	if strings.HasPrefix(s, ".") {
		s = s[1:]
		if digits() == 0 {
			return false
		}
	}
	if s == "" {
		return true
	}
	if s[0] != 'e' && s[0] != 'E' {
		return false
	}
	s = s[1:]
	if s != "" && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	n := digits()
	return n > 0 && n <= 6 && s == ""
}

// compare orders sites: a known pointer before an unknown one, then by the
// pointer's segments in byte order, then by complete schema location, keyword
// and property. The location and the keyword are read only for sites at the
// same pointer.
func (p *projection) compare(a, b *violationSite) int {
	if a.unknown() != b.unknown() {
		if a.unknown() {
			return 1
		}
		return -1
	}
	if !a.unknown() {
		if c := slices.Compare(a.at(), b.at()); c != 0 {
			return c
		}
	}
	if c := p.compareLocations(a, b); c != 0 {
		return c
	}
	return cmp.Or(strings.Compare(a.keyword, b.keyword), strings.Compare(a.property, b.property))
}

// compareLocations orders a and b by their complete schema locations in byte
// order, reading them only as far as they differ. Sites of one schema differ
// at most in their keyword tokens, however long its URL.
func (p *projection) compareLocations(a, b *violationSite) int {
	x, y := p.location(a), p.location(b)
	if a.node.SchemaURL == b.node.SchemaURL {
		x.text, y.text = "", ""
	}
	for {
		c, more := x.next()
		d, moreOther := y.next()
		switch {
		case !more && !moreOther:
			return 0
		case !more:
			return -1
		case !moreOther:
			return 1
		case c != d:
			return cmp.Compare(c, d)
		}
	}
}

// key reads s's keyword, property and keyword tokens, once.
func (p *projection) key(s *violationSite) {
	if s.keyed {
		return
	}
	s.keyed = true
	s.keyword, s.property = keywordOf(s.node.ErrorKind)
	if s.names != nil {
		s.property = s.names.property
	} else if !s.referenced && refusedUnevaluated(s.node) {
		s.keyword = "unevaluatedProperties"
		if at := s.node.InstanceLocation; len(at) > 0 {
			s.property = at[len(at)-1]
		}
	}
	s.tokens = p.keywordTokens(s.node)
}

// refusedUnevaluated reports whether node, by its place, is a member refused by
// a false that is unevaluatedProperties' own subschema: the library validates
// each unevaluated member at its own place, so the member is the node's. A leaf
// of a subschema under the keyword keeps its own row, and the place says
// nothing of a false a reference named (violationSite.referenced).
func refusedUnevaluated(node *jsonschema.ValidationError) bool {
	if _, ok := node.ErrorKind.(*kind.FalseSchema); !ok {
		return false
	}
	_, fragment, ok := strings.Cut(node.SchemaURL, "#")
	if !ok {
		return false
	}
	location, ok := fragmentTokens(fragment)
	return ok && underUnevaluated(location)
}

// underUnevaluated reports whether location, a schema location's tokens, is
// unevaluatedProperties' own subschema: its last token is the keyword, in a
// keyword's place. A token is a keyword's place but after a keyword that maps
// names to schemas, where it is a name, or one that lists them, where it is
// an index; a draft-7 items lists them when the token after it is an index.
func underUnevaluated(location []string) bool {
	for i := 0; i < len(location); i++ {
		switch location[i] {
		case "unevaluatedProperties":
			if i == len(location)-1 {
				return true
			}
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies",
			"allOf", "anyOf", "oneOf", "prefixItems":
			i++
		case "items":
			if i+1 < len(location) && isIndex(location[i+1]) {
				i++
			}
		}
	}
	return false
}

// isIndex reports whether token is an array index: decimal digits only.
func isIndex(token string) bool {
	for i := range len(token) {
		if token[i] < '0' || token[i] > '9' {
			return false
		}
	}
	return token != ""
}

// propertyNamesPointer is the place of the object whose property name node, a
// propertyNames node, failed, and whether it is known exactly. chain is
// node's ancestors from the root, instance the arguments validated and
// resourceURL the tool's schema's.
//
// The library's own location for node is a slice that validating a later
// sibling overwrites, so it is never read. The place is taken from the
// nearest anchor on chain instead, a node holding its own copy of its place
// (propertyNamesAnchor). The pointer is the anchor's place followed by the
// names of the properties keywords between the anchor's schema and the
// propertyNames keyword's, and holds only if the arguments have an object
// there with the name. Every other case is unknown: the walk never goes past
// the anchor, since a node further up may sit at another place, the library
// making no node where it steps into a member.
func propertyNamesPointer(chain []*jsonschema.ValidationError, node *jsonschema.ValidationError, instance any, resourceURL string) (pointer []string, known bool) {
	names, ok := node.ErrorKind.(*kind.PropertyNames)
	if !ok {
		return nil, false
	}
	parent, ok := strings.CutSuffix(node.SchemaURL, "/propertyNames")
	if !ok {
		return nil, false
	}
	schema, at, ok := propertyNamesAnchor(chain, parent, resourceURL)
	if !ok {
		return nil, false
	}
	rest, ok := strings.CutPrefix(parent, schema)
	if !ok || rest != "" && rest[0] != '/' {
		return nil, false
	}
	tokens, ok := fragmentTokens(rest)
	if !ok || len(tokens)%2 != 0 {
		return nil, false
	}
	pointer = make([]string, 0, len(at)+len(tokens)/2)
	pointer = append(pointer, at...)
	for i := 0; i < len(tokens); i += 2 {
		if tokens[i] != "properties" {
			return nil, false
		}
		pointer = append(pointer, tokens[i+1])
	}
	object, ok := valueAt(instance, pointer).(map[string]any)
	if !ok {
		return nil, false
	}
	if _, ok := object[names.Property]; !ok {
		return nil, false
	}
	return pointer, true
}

// propertyNamesAnchor is the nearest anchor on chain for a propertyNames
// keyword of the schema at parent: its schema and its place in the arguments.
// An anchor is a $ref, whose schema is its target, validated against the
// same value; a group, whose schema is its own; or an anyOf, allOf or oneOf,
// whose schema is the branch parent runs through, and ok is false when parent
// runs through none. With none on chain, the anchor is the root schema at
// the root.
func propertyNamesAnchor(chain []*jsonschema.ValidationError, parent, resourceURL string) (schema string, at []string, ok bool) {
	for _, ancestor := range slices.Backward(chain) {
		var keyword string
		switch k := ancestor.ErrorKind.(type) {
		case *kind.Reference:
			return k.URL, ancestor.InstanceLocation, true
		case *kind.Group:
			return ancestor.SchemaURL, ancestor.InstanceLocation, true
		case *kind.AnyOf:
			keyword = "/anyOf/"
		case *kind.AllOf:
			keyword = "/allOf/"
		case *kind.OneOf:
			keyword = "/oneOf/"
		default:
			continue
		}
		branch, ok := compositeBranch(ancestor.SchemaURL, keyword, parent)
		return branch, ancestor.InstanceLocation, ok
	}
	return resourceURL + "#", nil, true
}

// compositeBranch is the location of the branch of the composite at
// location, its keyword written as "/anyOf/", that parent runs through, and
// whether parent runs through one.
func compositeBranch(location, keyword, parent string) (string, bool) {
	rest, ok := strings.CutPrefix(parent, location)
	if !ok {
		return "", false
	}
	if rest, ok = strings.CutPrefix(rest, keyword); !ok {
		return "", false
	}
	digits := 0
	for digits < len(rest) && '0' <= rest[digits] && rest[digits] <= '9' {
		digits++
	}
	if digits == 0 || digits < len(rest) && rest[digits] != '/' {
		return "", false
	}
	return parent[:len(parent)-len(rest)+digits], true
}

// keywordOf names the keyword k failed, and the property its keyword path
// names after it, as dependentRequired's does. A draft-7 dependency is
// the schema's dependencies keyword, which the library names dependency.
func keywordOf(k jsonschema.ErrorKind) (keyword, property string) {
	switch k := k.(type) {
	case *kind.Dependency:
		return "dependencies", k.Prop
	case *kind.Not:
		return "not", ""
	case *kind.FalseSchema:
		return "false", ""
	case *kind.RefCycle:
		return "refCycle", ""
	case *kind.InvalidJsonValue:
		return "invalidJsonValue", ""
	}
	switch path := k.KeywordPath(); len(path) {
	case 0:
		return "", ""
	case 1:
		return path[0], ""
	default:
		return path[0], path[1]
	}
}

// location reads s's complete schema location: the fragment of its schema's
// URL after the tool's resource URL, its percent-encoding undone, then its
// keyword tokens.
func (p *projection) location(s *violationSite) locationReader {
	p.key(s)
	url, resource := s.node.SchemaURL, p.inv.resourceURL
	if resource != "" && len(url) > len(resource) && url[len(resource)] == '#' && strings.HasPrefix(url, resource) {
		return locationReader{text: url[len(resource)+1:], encoded: true, tokens: s.tokens}
	}
	return locationReader{text: url, tokens: s.tokens}
}

// shownLocation is s's schema location cut to maxViolationText on a UTF-8
// boundary, and whether it was cut. It reads no more of it than that.
func (p *projection) shownLocation(s *violationSite) (string, bool) {
	r := p.location(s)
	shown := make([]byte, 0, maxViolationText/2)
	for len(shown) <= maxViolationText {
		c, ok := r.next()
		if !ok {
			return string(shown), false
		}
		shown = append(shown, c)
	}
	return string(shown[:cutBoundary(shown, maxViolationText)]), true
}

// locationReader reads a schema location a byte at a time, so that a location
// of any length is compared, or cut, without being built.
type locationReader struct {
	// text is the rest of the location's URL part, percent-encoded if encoded.
	text    string
	encoded bool
	// tokens are the keyword tokens still to read; token is the rest of the
	// one being read, which a "/" opened.
	tokens []string
	token  string
	// escaped is the second byte of a token's escape, 0 for none.
	escaped byte
}

// next returns the location's next byte, and false at its end.
func (r *locationReader) next() (byte, bool) {
	if c := r.escaped; c != 0 {
		r.escaped = 0
		return c, true
	}
	if text := r.text; text != "" {
		if r.encoded && text[0] == '%' && len(text) > 2 && isHex(text[1]) && isHex(text[2]) {
			r.text = text[3:]
			return unhex(text[1])<<4 | unhex(text[2]), true
		}
		r.text = text[1:]
		return text[0], true
	}
	if r.token == "" {
		if len(r.tokens) == 0 {
			return 0, false
		}
		r.token, r.tokens = r.tokens[0], r.tokens[1:]
		return '/', true
	}
	c := r.token[0]
	r.token = r.token[1:]
	switch c {
	case '~':
		r.escaped = '0'
		return '~', true
	case '/':
		r.escaped = '1'
		return '~', true
	}
	return c, true
}

// keywordTokens is the place of node's keyword within its schema: a draft-4
// exclusive bound is held by maximum or minimum, and a false schema is its
// own place.
func (p *projection) keywordTokens(node *jsonschema.ValidationError) []string {
	switch k := node.ErrorKind.(type) {
	case *kind.Dependency:
		return []string{"dependencies", k.Prop}
	case *kind.Not:
		return []string{"not"}
	case *kind.FalseSchema, *kind.RefCycle, *kind.InvalidJsonValue:
		return nil
	case *kind.ExclusiveMaximum:
		if p.draft4(node.SchemaURL) {
			return []string{"maximum"}
		}
	case *kind.ExclusiveMinimum:
		if p.draft4(node.SchemaURL) {
			return []string{"minimum"}
		}
	}
	return node.ErrorKind.KeywordPath()
}

// draft4 reports whether the schema at location is of draft 4, where an
// exclusive bound is maximum's or minimum's and exclusiveMaximum a boolean.
func (p *projection) draft4(location string) bool {
	if !p.inv.schema.holdsDraft4() {
		return false
	}
	if p.locations == nil {
		p.locations = schemasByLocation(p.inv.schema.compiled)
	}
	s := p.locations[location]
	return s != nil && s.DraftVersion == 4
}

// schemasByLocation indexes root and the schemas it applies or refers to by
// location, in one walk of them.
func schemasByLocation(root *jsonschema.Schema) map[string]*jsonschema.Schema {
	index := map[string]*jsonschema.Schema{}
	var add func(s *jsonschema.Schema)
	add = func(s *jsonschema.Schema) {
		if s == nil {
			return
		}
		if _, seen := index[s.Location]; seen {
			return
		}
		index[s.Location] = s
		for _, sub := range subschemas(s) {
			add(sub)
		}
	}
	add(root)
	return index
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c >= 'a':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

// fixedPart is what a violation always carries, whatever room its sides get.
// note is the length of the float note message ends with, 0 for none.
type fixedPart struct {
	pointer, keyword, location, property, message string
	note                                          int
	unknown, cut                                  bool
}

// fixed is the fixed part of s's violation.
func (p *projection) fixed(s *violationSite) fixedPart {
	f := fixedPart{unknown: s.unknown()}
	var cut bool
	f.location, f.cut = p.shownLocation(s)
	f.keyword, cut = cappedText(s.keyword)
	f.cut = f.cut || cut
	if !f.unknown {
		f.pointer, cut = cappedPointer(s.at())
		f.cut = f.cut || cut
	}
	f.property, cut = cappedText(s.property)
	f.cut = f.cut || cut
	f.message, cut = violationMessage(s.node.InstanceLocation, func(w *cappedWriter) { f.note = s.inv.leafText(s.node, w) })
	f.cut = f.cut || cut
	return f
}

// fixedAt is the fixed part of a violation of keyword at at, its reason
// written by text.
func fixedAt(at []string, keyword string, text func(w *cappedWriter)) fixedPart {
	pointer, pointerCut := cappedPointer(at)
	message, messageCut := violationMessage(at, text)
	return fixedPart{pointer: pointer, keyword: keyword, message: message, cut: pointerCut || messageCut}
}

// sides writes the two sides of s's violation, the fields its keyword has.
// The value's kind and preview are read from the instance at the pointer,
// never from the kind; under propertyNames the instance is the property's
// name.
func (p *projection) sides(w *violationWriter, s *violationSite) {
	var instance any
	if s.names != nil {
		instance = s.names.property
	} else {
		instance = valueAt(s.inv.instance, s.node.InstanceLocation)
	}
	w.str(&w.v.Actual.Kind, instanceKind(instance))
	switch instance.(type) {
	case nil, bool, string, json.Number, float64:
		if text, ok := w.preview(instance); ok {
			w.v.Actual.Value = text
		}
	}
	expected, actual := &w.v.Expected, &w.v.Actual
	switch k := s.node.ErrorKind.(type) {
	case *kind.Type:
		w.texts(&expected.Types, &expected.Omitted, k.Want, len(k.Want))
	case *kind.Required:
		w.texts(&expected.Names, &expected.Omitted, k.Missing, len(k.Missing))
	case *kind.Dependency:
		w.texts(&expected.Names, &expected.Omitted, k.Missing, len(k.Missing))
	case *kind.DependentRequired:
		w.texts(&expected.Names, &expected.Omitted, k.Missing, len(k.Missing))
	case *kind.AdditionalProperties:
		w.texts(&actual.Names, &actual.Omitted, leastNames(k.Properties, maxSideEntries), len(k.Properties))
	case *kind.Enum:
		w.previews(&expected.Values, &expected.Omitted, k.Want)
	case *kind.Const:
		w.previews(&expected.Values, &expected.Omitted, []any{k.Want})
	case *kind.Minimum:
		w.bound(k.Want)
	case *kind.Maximum:
		w.bound(k.Want)
	case *kind.ExclusiveMinimum:
		w.bound(k.Want)
	case *kind.ExclusiveMaximum:
		w.bound(k.Want)
	case *kind.MultipleOf:
		w.bound(k.Want)
	case *kind.MinLength:
		w.limitAndCount(k.Want, k.Got)
	case *kind.MaxLength:
		w.limitAndCount(k.Want, k.Got)
	case *kind.MinItems:
		w.limitAndCount(k.Want, k.Got)
	case *kind.MaxItems:
		w.limitAndCount(k.Want, k.Got)
	case *kind.MinProperties:
		w.limitAndCount(k.Want, k.Got)
	case *kind.MaxProperties:
		w.limitAndCount(k.Want, k.Got)
	case *kind.Pattern:
		w.text(&expected.Pattern, k.Want)
	case *kind.Format:
		w.text(&expected.Format, k.Want)
	case *kind.Contains:
		w.number(&actual.Count, 0)
	case *kind.MinContains:
		w.limitAndCount(k.Want, len(k.Got))
		w.indexes(&actual.Indexes, &actual.Omitted, k.Got)
	case *kind.MaxContains:
		w.limitAndCount(k.Want, len(k.Got))
		w.indexes(&actual.Indexes, &actual.Omitted, k.Got)
	case *kind.UniqueItems:
		w.indexes(&actual.Indexes, &actual.Omitted, k.Duplicates[:])
		if items, ok := instance.([]any); ok && 0 <= k.Duplicates[0] && k.Duplicates[0] < len(items) {
			w.previews(&actual.Values, &actual.Omitted, items[k.Duplicates[0]:k.Duplicates[0]+1])
		}
	case *kind.OneOf:
		w.indexes(&expected.Indexes, &expected.Omitted, k.Subschemas)
	case *kind.AdditionalItems:
		w.number(&actual.Count, k.Count)
	}
}

// failureBuilder builds a failure's list within the list's budgets.
type failureBuilder struct {
	failure InputValidationFailure
	// bytes is what the list's field values may still take; nodes what its
	// previews may still write.
	bytes int
	nodes previewBudget
}

// newFailureBuilder starts the list of a failure.
func newFailureBuilder() *failureBuilder {
	return &failureBuilder{
		bytes: maxFailureBytes,
		nodes: previewBudget{nodes: maxFailureNodes, bytes: math.MaxInt},
	}
}

// add appends the violation of f and the sides sides writes, or, when f does
// not fit the smaller of maxViolationBytes and what the list has left, counts
// it as omitted: a violation goes in whole or not at all. The sides take what
// is left of that, entry by entry. A message's float note counts against
// neither, so it never leaves a violation or an entry out. A note is under
// maxValidationMessageBytes, the message holding it whole (noteFits), so a
// list's field values take at most maxFailureBytes and
// maxValidationMessages times that.
func (b *failureBuilder) add(f fixedPart, sides func(w *violationWriter)) {
	size := -f.note
	for _, s := range [...]string{f.pointer, f.keyword, f.location, f.property, f.message} {
		size += len(s)
	}
	budget := min(maxViolationBytes, b.bytes)
	if size > budget {
		b.failure.Omitted++
		b.failure.Cut = true
		return
	}
	room := budget - size
	b.failure.Violations = append(b.failure.Violations, InputViolation{
		Pointer: f.pointer, PointerUnknown: f.unknown, Keyword: f.keyword, SchemaLocation: f.location,
		Property: f.property, Message: f.message,
	})
	w := &violationWriter{
		v:     &b.failure.Violations[len(b.failure.Violations)-1],
		room:  room,
		cut:   f.cut,
		nodes: &b.nodes,
	}
	if sides != nil {
		sides(w)
	}
	w.v.Cut = w.cut
	b.failure.Cut = b.failure.Cut || w.cut
	b.bytes -= size + room - w.room
}

// violationWriter writes a violation's sides within the room its budget
// leaves them, counted in the bytes of their values. v is the violation in
// the list, good until the list's next add.
type violationWriter struct {
	v     *InputViolation
	room  int
	cut   bool
	nodes *previewBudget
}

// take takes n bytes of the room, or reports false and cuts the violation.
func (w *violationWriter) take(n int) bool {
	if n > w.room {
		w.cut = true
		return false
	}
	w.room -= n
	return true
}

// str sets *dst to s, already within maxViolationText, if it fits.
func (w *violationWriter) str(dst *string, s string) {
	if s != "" && w.take(len(s)) {
		*dst = s
	}
}

// text sets *dst to s, cut to maxViolationText, if it fits.
func (w *violationWriter) text(dst *string, s string) {
	text, cut := cappedText(s)
	w.cut = w.cut || cut
	w.str(dst, text)
}

// number sets *dst to n if it fits.
func (w *violationWriter) number(dst **int, n int) {
	if w.take(decimalLen(n)) {
		*dst = &n
	}
}

// limitAndCount sets the schema's limit and the value's count.
func (w *violationWriter) limitAndCount(limit, count int) {
	w.number(&w.v.Expected.Limit, limit)
	w.number(&w.v.Actual.Count, count)
}

// bound sets the expected bound, as boundText renders r, if it fits.
func (w *violationWriter) bound(r *big.Rat) {
	text, exact := boundText(r)
	if w.take(len(text)) {
		w.v.Expected.Bound = &ViolationBound{Text: text, Exact: exact}
	}
}

// reserve takes room for an omitted count of up to total.
func (w *violationWriter) reserve(total int) {
	if total > 0 {
		w.room -= decimalLen(total)
	}
}

// omit counts n entries left out of a side's list.
func (w *violationWriter) omit(omitted *int, n int) {
	if n > 0 {
		*omitted += n
		w.cut = true
	}
}

// texts lists items, each cut to maxViolationText, up to maxSideEntries and
// while they fit; the rest of total counts as omitted.
func (w *violationWriter) texts(list *[]string, omitted *int, items []string, total int) {
	w.reserve(total)
	for _, item := range items {
		if len(*list) == maxSideEntries {
			break
		}
		text, cut := cappedText(item)
		if !w.take(len(text)) {
			break
		}
		w.cut = w.cut || cut
		*list = append(*list, text)
	}
	w.omit(omitted, total-len(*list))
}

// previews lists previews of values, up to maxSideEntries and while they fit
// the room and the list's nodes; the rest count as omitted.
func (w *violationWriter) previews(list *[]string, omitted *int, values []any) {
	w.reserve(len(values))
	for _, v := range values {
		if len(*list) == maxSideEntries {
			break
		}
		text, ok := w.preview(v)
		if !ok {
			break
		}
		*list = append(*list, text)
	}
	w.omit(omitted, len(values)-len(*list))
}

// preview writes a preview of v within the room and the nodes left. A preview
// that writes nothing gives its nodes back.
func (w *violationWriter) preview(v any) (string, bool) {
	limit := min(maxViolationText, w.room)
	if limit <= 0 || w.nodes.nodes <= 0 {
		w.cut = true
		return "", false
	}
	before := *w.nodes
	text, cut := preview(v, limit, w.nodes)
	if text == "" || !w.take(len(text)) {
		*w.nodes = before
		w.cut = true
		return "", false
	}
	w.cut = w.cut || cut
	return text, true
}

// indexes lists items up to maxSideEntries and while they fit; the rest count
// as omitted.
func (w *violationWriter) indexes(list *[]int, omitted *int, items []int) {
	if len(items) == 0 {
		return
	}
	w.reserve(len(items))
	for _, index := range items {
		if len(*list) == maxSideEntries || !w.take(decimalLen(index)) {
			break
		}
		*list = append(*list, index)
	}
	w.omit(omitted, len(items)-len(*list))
}

// cappedPointer is at as a JSON Pointer of at most maxViolationText bytes,
// escaped as it is written, and whether it was cut.
func cappedPointer(at []string) (string, bool) {
	w := newCappedWriter(maxViolationText)
	writePointer(w, at)
	return w.String(), w.Cut()
}

// cappedText is s cut to maxViolationText on a UTF-8 boundary, copied when
// cut so that it holds no more of s, and whether it was cut.
func cappedText(s string) (string, bool) {
	n := cutBoundary(s, maxViolationText)
	if n == len(s) {
		return s, false
	}
	return strings.Clone(s[:n]), true
}

// violationMessage is the line the default refusal writes for a failure at at
// whose reason text writes, built within its bounds, and whether it is cut:
// shorter than the line written whole.
func violationMessage(at []string, text func(w *cappedWriter)) (string, bool) {
	textCut, textLen := false, 0
	message := cappedValidationLine(at, func(w *cappedWriter) {
		text(w)
		textCut, textLen = w.Cut(), len(w.buf)
	})
	return message, textCut || pointerLonger(at, maxValidationMessageBytes-len(": ")-textLen)
}

// pointerLonger reports whether at, as validationLine shows it, takes more
// than n bytes. It stops counting past n.
func pointerLonger(at []string, n int) bool {
	if len(at) == 0 {
		return len("<root>") > n
	}
	size := 0
	for _, segment := range at {
		size += len("/") + len(segment) + strings.Count(segment, "~") + strings.Count(segment, "/")
		if size > n {
			return true
		}
	}
	return false
}

// leastNames returns the n least of names in byte order, from one scan that
// keeps at most n.
func leastNames(names []string, n int) []string {
	if len(names) <= n {
		least := slices.Clone(names)
		slices.Sort(least)
		return least
	}
	least := make([]string, 0, n)
	for _, name := range names {
		if len(least) == n {
			if name >= least[n-1] {
				continue
			}
			least = least[:n-1]
		}
		at, _ := slices.BinarySearch(least, name)
		least = slices.Insert(least, at, name)
	}
	return least
}

// instanceKind names v's JSON type, "" for a value no JSON decodes to.
func instanceKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case json.Number, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return "number"
	}
	return ""
}

// decimalLen is how many bytes n takes in decimal.
func decimalLen(n int) int {
	var scratch [24]byte
	return len(strconv.AppendInt(scratch[:0], int64(n), 10))
}
