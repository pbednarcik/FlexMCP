package server

import (
	"cmp"
	"encoding/binary"
	"encoding/json"
	"maps"
	"math"
	"math/bits"
	"math/rand/v2"
	"slices"
	"strconv"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// A number binds, into a float64 field or through GetFloat, as the float64
// nearest its literal, which can lie past a bound the literal is within:
// 1e-400 binds 0, 0.99999999999999999999 binds 1. A number is judged both as
// written, which a field of another type binds, and as that float64
// (floatArguments), whether a schema types it as number or none types it,
// unless the schema restricts it to integer (restrictionWalk): then it
// is judged as written alone, since one past 2^53 binds whole into an
// integer field.

// numberTypeBit, integerTypeBit, objectTypeBit and arrayTypeBit are the bits
// jsonschema.Types holds for the types number, integer, object and array,
// which it exports no test for.
var (
	numberTypeBit, integerTypeBit = typeBit("number"), typeBit("integer")
	objectTypeBit, arrayTypeBit   = typeBit("object"), typeBit("array")
)

// typeBit returns the bit jsonschema.Types holds for the type called name.
func typeBit(name string) int {
	var types jsonschema.Types
	types.Add(name)
	return int(types)
}

// floatArguments returns value, a validator tree that schema's compiled
// schema passed, with every number in it that the schema does not restrict
// to integer (restrictionWalk) as the float64 nearest its literal, and
// whether there was a number whose float64 is not its literal's value there;
// value is left as it is. A tree whose every number is its float64's value,
// as every one a float64 was encoded to is, is left after one pass over it,
// in which nothing is allocated.
func floatArguments(schema *cachedToolSchema, value any) (any, bool) {
	if !holdsInexactNumber(value) {
		return value, false
	}
	facts := schema.restrictions()
	w := restrictionWalk{facts: facts, budget: walkBudget(countValues(value)) + facts.allowance}
	if facts.past {
		return w.floats(value, never)
	}
	floats, inexact := w.floats(value, facts.root)
	if w.over() {
		return w.floats(value, never)
	}
	return floats, inexact
}

// restrictions returns the restrictionFacts of e's schema, gathered once, by
// the first call that needs them, while calls that need them at the same
// moment wait for them, and kept with e.
func (e *cachedToolSchema) restrictions() *restrictionFacts {
	if facts := e.restricted.Load(); facts != nil {
		return facts
	}
	e.gathering.Lock()
	defer e.gathering.Unlock()
	if e.restricted.Load() == nil {
		e.restricted.Store(gatherRestrictions(e.compiled))
	}
	return e.restricted.Load()
}

// A number is restricted to integer, and judged as written alone, when one
// schema it must pass restricts it: one listing integer among its types and
// not number, or one that reaches such a schema through $ref or allOf, so
// {"type":"integer","allOf":[{"minimum":0}]} does; or when every branch of
// an alternative that can hold a number does: each of anyOf, each of oneOf,
// or then and else alike, leaving out a branch whose type lists neither
// number nor integer, as {"type":"null"} beside {"type":"integer"}, so long
// as one is left. A member or an item must pass the schemas its parent must
// pass apply to it: properties, patternProperties, else additionalProperties;
// prefixItems, else items, or before draft 2020-12 items, else
// additionalItems; and those every branch of such an alternative of its
// parent's applies, leaving out at a member a branch whose type excludes
// object and at an item one whose type excludes array, which the parent
// cannot pass, as {"type":"null"} beside a model (Pydantic's Optional[Model])
// or {"type":"string"} beside a list, so long as one is left. Before draft
// 2019-09 a schema with $ref is its $ref alone, as the validator takes it
// (refOnly). Restricting nothing: one branch of an alternative, if, then
// without else, contains, dependentSchemas, dependencies, the unevaluated
// keywords, not, the target of $dynamicRef and $recursiveRef and all below
// it, decided while the value is validated, and a step from a schema to one
// that leads back to it on the same value (a loop, restrictionNode). The
// last is a choice, stricter than the validator, which fails a branch that
// meets a schema again on the same value rather than the value: a loop with
// an exit through anyOf, oneOf or then and else can admit integers alone and
// still restricts nothing.
//
// restrictionWalk decides it in one pass down the value, carrying to each
// value a formula over the schemas that apply to it: an atom holds when its
// schema restricts the value, a formula over schemas the value must pass
// when one of them holds, and one over an alternative's branches when each
// does. Formulas are interned, so equal ones are one, a schema that is its
// $ref alone stands for its target (alias), and a step is remembered by what
// it names (edge), so each formula is built once per (formula, edge) and
// judged once, however many values share it: every item past a tuple, every
// key no schema tells apart, every level of a recursive schema. The one
// exception is a step from the formula of a schema that applies no other and
// holds no pattern of its own: only that it was taken is kept, and it is
// taken again, uncharged, each later time (restrictionSteps.stepped).
//
// What the schema alone decides is gathered once, within a bound of its own
// (restrictionFactsBase), and kept with it (restrictionFacts), read by every
// call and written by none: its loops, the shape and restriction of each
// schema, and the index of each long allOf. Past that bound every number
// under the schema is restricted by nothing and judged as its float64 too,
// which is only stricter. The formula for each step a call takes it works
// out itself, kept for that call alone: a unit per value's formula moved
// (walkBudget) and, beside them, within an allowance of the facts' bound
// (restrictionFacts.allowance), a unit per schema stepped into, per pattern
// tried and per term of a formula built. Past the two every number of the
// call is judged as its float64 too. The units a call spends are the same in
// any order its members are met in, so whether a call runs or is refused
// depends on the call and the schema alone, not on the calls before it or the
// order of a map; a refusal lists its failures in no set order.

// walkBaseBudget and walkBudgetPerValue bound a call's restrictionWalk
// (walkBudget) beside its allowance. A unit of work is a value's formula
// moved, a schema stepped into, a pattern tried or a term of a formula
// built; what a unit keeps varies with the schema, from a map entry to a
// formula of many terms.
const (
	walkBaseBudget     = 4096
	walkBudgetPerValue = 4
)

// walkBudget returns the units of work a walk may do over arguments of
// values values.
func walkBudget(values int) int {
	return walkBaseBudget + walkBudgetPerValue*values
}

// restrictionFactsBase and restrictionFactsPerReference bound the work of
// gathering a schema's restrictionFacts, per reference to a schema the walk
// can read, about what compiling it did; a call's allowance is the same
// bound. A unit of gathering is a step from a schema to one it applies, a
// pattern gathered into what a schema can step into a member by, or a member
// of a long allOf indexed or a name it names (indexMixins).
const (
	restrictionFactsBase         = 1 << 16
	restrictionFactsPerReference = 32
)

// countValues returns the number of values in value, a validator tree, value
// itself included.
func countValues(value any) int {
	n := 1
	switch v := value.(type) {
	case map[string]any:
		for _, member := range v {
			n += countValues(member)
		}
	case []any:
		for _, item := range v {
			n += countValues(item)
		}
	}
	return n
}

// restrictionFacts is what restrictionWalk reads of a compiled schema that
// depends on the schema alone, kept with it (cachedToolSchema.restrictions)
// and shared by every call, gathered once (gatherRestrictions), read by every
// call and written by none: its nodes, the names their properties hold, the
// patterns of their patternProperties, and mixins, the mixinIndex of each
// node's allOf longer than mixinsIndexed. atoms is the number of atoms, the
// formulas the facts number; allowance the units a call may spend on its
// steps beside its values', the facts' bound. past reports that gathering
// passed its bound: the schema then restricts nothing.
type restrictionFacts struct {
	past      bool
	root      *formula
	nodes     []restrictionNode
	index     map[*jsonschema.Schema]int32
	names     map[string]int32
	nameList  []string
	patterns  []jsonschema.Regexp
	mixins    map[int32]*mixinIndex
	atoms     int
	allowance int
}

// pastFacts are the facts of a schema whose gathering passed its bound.
var pastFacts = &restrictionFacts{past: true}

// restrictionNode is a schema the walk can read. read is the node whose
// keywords the walk reads for it: itself, or, for a schema that is its $ref
// alone (alias), its target's, so that the many schemas that only name one
// share its formulas; -1 when such a step lies on a loop. loop numbers the
// loop of schemas it lies on, from 1, 0 for none: the strongly connected
// component of the schemas $ref, allOf, anyOf, oneOf, then and else lead to
// (eachApplied), when that holds a step back to a schema of it, so that the
// schema reaches itself on one value; a step around one restricts nothing,
// whichever schema of it comes first. atom is the formula of read, never for
// none. shape, additional and patterns are what the schema and the schemas it
// leads to hold: whether they can step into an item, the longest tuple, an
// additionalProperties schema, and the patterns of their patternProperties.
// own pairs its own patternProperties with their schemas' nodes. references
// counts the keywords that lead to it, through the aliases of a read node
// too: a node one keyword leads to is stepped into once per step of the
// schema that leads to it, so its steps are not kept (below).
type restrictionNode struct {
	schema                *jsonschema.Schema
	read, loop            int32
	references            int32
	atom                  *formula
	shape                 shape
	restricts, additional bool
	patterns              []int32
	own                   []ownPattern
}

type ownPattern struct {
	pattern, node int32
}

// shape is whether a schema and the schemas it leads to hold a keyword for
// an item, and the longest prefixItems or items array among them.
type shape struct {
	items bool
	tuple int
}

func (sh shape) with(other shape) shape {
	return shape{items: sh.items || other.items, tuple: max(sh.tuple, other.tuple)}
}

// ownShape returns the shape of schema's own keywords.
func ownShape(schema *jsonschema.Schema) shape {
	_, additionalItems := schema.AdditionalItems.(*jsonschema.Schema)
	sh := shape{
		items: schema.Items != nil || additionalItems || len(schema.PrefixItems) > 0 || schema.Items2020 != nil,
		tuple: len(schema.PrefixItems),
	}
	if items, ok := schema.Items.([]*jsonschema.Schema); ok {
		sh.tuple = max(sh.tuple, len(items))
	}
	return sh
}

// readOf returns the node read for schema, -1 for nil, for a schema the walk
// cannot reach and for one whose $ref alone leads around a loop.
func (f *restrictionFacts) readOf(schema *jsonschema.Schema) int32 {
	n, ok := f.index[schema]
	if !ok {
		return -1
	}
	return f.nodes[n].read
}

// atomOf returns the formula that holds when schema restricts the value.
func (f *restrictionFacts) atomOf(schema *jsonschema.Schema) *formula {
	n, ok := f.index[schema]
	if !ok {
		return never
	}
	return f.nodes[n].atom
}

// onLoop reports whether nodes a and b lie on one loop.
func (f *restrictionFacts) onLoop(a, b int32) bool {
	loop := f.nodes[a].loop
	return loop != 0 && loop == f.nodes[b].loop
}

// formula is a condition on the schemas that apply to one value: the atom of
// node, or, when node is negative, every term (all) or one of them, terms in
// the order of their ids. held is whether it holds, tuple the longest tuple
// its schemas reach, and patterns the patterns they can step into a member
// by. never, one of no terms, holds for no value.
type formula struct {
	node      int32
	all, held bool
	terms     []*formula
	id, tuple int
	patterns  []int32
}

var never = &formula{node: -1}

// gatherTerms appends to kept the terms of a formula over terms, all of them
// or one: never left out, a term over all or one alike spread into its own
// terms, in the order of their ids, once each. decided is the formula when
// that settles it: never, for none or for a never among all, or the one term.
func gatherTerms(kept []*formula, all bool, terms []*formula) ([]*formula, *formula) {
	for _, t := range terms {
		switch {
		case t == never:
			if all {
				return kept, never
			}
		case t.node < 0 && t.all == all:
			kept = append(kept, t.terms...)
		default:
			kept = append(kept, t)
		}
	}
	slices.SortFunc(kept, func(a, b *formula) int { return a.id - b.id })
	kept = slices.Compact(kept)
	switch len(kept) {
	case 0:
		return kept, never
	case 1:
		return kept, kept[0]
	}
	return kept, nil
}

// joinKey appends to key what interns the formula over kept, all of them or
// one.
func joinKey(key []byte, all bool, kept []*formula) []byte {
	if all {
		key = append(key, 1)
	} else {
		key = append(key, 0)
	}
	for _, t := range kept {
		key = binary.AppendUvarint(key, uint64(t.id))
	}
	return key
}

// newFormula returns the formula over kept, all of them or one, numbered id,
// what it holds, reaches and steps by worked out from its terms.
func newFormula(all bool, kept []*formula, id int) *formula {
	f := &formula{node: -1, all: all, held: all, terms: slices.Clone(kept), id: id}
	var patterns idSet
	for _, t := range kept {
		if t.held != all {
			f.held = !all
		}
		f.tuple = max(f.tuple, t.tuple)
		patterns.add(t.patterns)
	}
	f.patterns, _ = patterns.set()
	return f
}

// idSet gathers a sorted set of ids: its own and those of other sets.
type idSet struct {
	own  []int32
	from [][]int32
}

func (s *idSet) add(ids []int32) {
	if len(ids) > 0 {
		s.from = append(s.from, ids)
	}
}

// set returns the set, one of the others when it adds nothing to that, and
// the ids it gathered to build a new one.
func (s *idSet) set() ([]int32, int) {
	if len(s.own) == 0 && len(s.from) > 0 && !slices.ContainsFunc(s.from, func(ids []int32) bool {
		return len(ids) != len(s.from[0]) || &ids[0] != &s.from[0][0]
	}) {
		return s.from[0], 0
	}
	if len(s.own) == 0 && len(s.from) == 0 {
		return nil, 0
	}
	ids := slices.Clone(s.own)
	for _, from := range s.from {
		ids = append(ids, from...)
	}
	n := len(ids)
	slices.Sort(ids)
	return slices.Clip(slices.Compact(ids)), n
}

func (s *idSet) reset() {
	s.own, s.from = s.own[:0], s.from[:0]
}

// gatherRestrictions returns the restrictionFacts of root, or pastFacts when
// gathering them passes its bound.
func gatherRestrictions(root *jsonschema.Schema) *restrictionFacts {
	g := factsGatherer{restrictionFacts: &restrictionFacts{
		index: make(map[*jsonschema.Schema]int32),
		names: make(map[string]int32),
	}}
	g.bound = restrictionFactsBase + restrictionFactsPerReference*g.discover(root)
	components := g.place()
	for n := range g.nodes {
		g.resolve(int32(n))
	}
	if !g.close(components) {
		return pastFacts
	}
	g.atoms = g.makeAtoms()
	for n := range g.nodes {
		if r := g.nodes[n].read; r >= 0 && r != int32(n) {
			g.nodes[r].references += g.nodes[n].references - 1
		}
	}
	g.root = g.atomOf(root)
	if !g.indexMixins() {
		return pastFacts
	}
	g.allowance = g.bound
	return g.restrictionFacts
}

// factsGatherer gathers restrictionFacts, its work counted in units against
// its bound.
type factsGatherer struct {
	*restrictionFacts
	spent, bound int
}

// unread marks a node whose read is not yet known.
const unread = -2

// discover numbers every schema below root that the walk can read, in an
// order their keywords fix, and every name and pattern they hold, and
// returns the references to them: the size of the schema graph, which
// compiling it walked. A schema that is its $ref alone before draft 2019-09
// (refOnly) leads to its $ref alone.
func (g *factsGatherer) discover(root *jsonschema.Schema) int {
	patterns := make(map[string]int32)
	references := 0
	todo := []*jsonschema.Schema{root}
	for len(todo) > 0 {
		s := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if s == nil {
			continue
		}
		references++
		if n, ok := g.index[s]; ok {
			g.nodes[n].references++
			continue
		}
		g.index[s] = int32(len(g.nodes))
		g.nodes = append(g.nodes, restrictionNode{schema: s, read: unread, references: 1})
		todo = append(todo, s.Ref)
		if refOnly(s) {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(s.Properties)) {
			if _, ok := g.names[name]; !ok {
				g.names[name] = int32(len(g.nameList))
				g.nameList = append(g.nameList, name)
			}
			todo = append(todo, s.Properties[name])
		}
		for _, pattern := range sortedPatterns(s) {
			if _, ok := patterns[pattern.String()]; !ok {
				patterns[pattern.String()] = int32(len(g.patterns))
				g.patterns = append(g.patterns, pattern)
			}
			todo = append(todo, s.PatternProperties[pattern])
		}
		if sub, ok := s.AdditionalProperties.(*jsonschema.Schema); ok {
			todo = append(todo, sub)
		}
		switch items := s.Items.(type) {
		case *jsonschema.Schema:
			todo = append(todo, items)
		case []*jsonschema.Schema:
			todo = append(todo, items...)
		}
		if sub, ok := s.AdditionalItems.(*jsonschema.Schema); ok {
			todo = append(todo, sub)
		}
		todo = append(todo, s.PrefixItems...)
		todo = append(todo, s.Items2020, s.Then, s.Else)
		todo = append(todo, s.AllOf...)
		todo = append(todo, s.AnyOf...)
		todo = append(todo, s.OneOf...)
	}
	for n := range g.nodes {
		s := g.nodes[n].schema
		if refOnly(s) {
			continue
		}
		for _, pattern := range sortedPatterns(s) {
			own := ownPattern{pattern: patterns[pattern.String()], node: g.index[s.PatternProperties[pattern]]}
			g.nodes[n].own = append(g.nodes[n].own, own)
		}
	}
	return references
}

// sortedPatterns returns the patterns of schema's patternProperties in the
// order of their text.
func sortedPatterns(schema *jsonschema.Schema) []jsonschema.Regexp {
	return slices.SortedFunc(maps.Keys(schema.PatternProperties), func(a, b jsonschema.Regexp) int {
		return cmp.Compare(a.String(), b.String())
	})
}

// eachApplied calls fn with the node of each schema node n's schema applies
// to the value it applies to (eachApplied).
func (g *factsGatherer) eachApplied(n int32, fn func(int32)) {
	eachApplied(g.nodes[n].schema, func(to *jsonschema.Schema) {
		if i, ok := g.index[to]; ok {
			fn(i)
		}
	})
}

// place numbers the loops of schemas (restrictionNode) by Tarjan's algorithm
// and returns the strongly connected components of the schemas eachApplied
// leads to, each after every one it leads to.
func (g *factsGatherer) place() [][]int32 {
	order, low := make([]int32, len(g.nodes)), make([]int32, len(g.nodes))
	placed := make([]bool, len(g.nodes))
	for n := range order {
		order[n] = -1
	}
	var stack []int32
	var components [][]int32
	next, loops := int32(0), int32(0)
	var visit func(v int32)
	visit = func(v int32) {
		order[v], low[v] = next, next
		next++
		bottom := len(stack)
		stack = append(stack, v)
		back := false
		g.eachApplied(v, func(to int32) {
			back = back || to == v
			switch {
			case placed[to]:
			case order[to] < 0:
				visit(to)
				low[v] = min(low[v], low[to])
			default:
				low[v] = min(low[v], order[to])
			}
		})
		if low[v] != order[v] {
			return
		}
		component := slices.Clone(stack[bottom:])
		stack = stack[:bottom]
		loop := int32(0)
		if len(component) > 1 || back {
			loops++
			loop = loops
		}
		for _, n := range component {
			placed[n] = true
			g.nodes[n].loop = loop
		}
		components = append(components, component)
	}
	for n := range g.nodes {
		if order[n] < 0 {
			visit(int32(n))
		}
	}
	return components
}

// resolve returns the node read for node n (restrictionNode), while n is its
// $ref alone and nothing else the walk reads (alias) its target's, unless the
// step to it lies on a loop.
func (g *factsGatherer) resolve(n int32) int32 {
	node := &g.nodes[n]
	if node.read != unread {
		return node.read
	}
	node.read = -1
	if !alias(node.schema) {
		node.read = n
	} else if to, ok := g.index[node.schema.Ref]; ok && !g.onLoop(n, to) {
		node.read = g.resolve(to)
	}
	return node.read
}

// close works out, one component after another, what each node and the
// schemas it leads to hold (restrictionNode) and whether it restricts the
// value to integer (restricts); false when that passes the bound.
func (g *factsGatherer) close(components [][]int32) bool {
	component := make([]int32, len(g.nodes))
	for c, members := range components {
		for _, n := range members {
			component[n] = int32(c)
		}
	}
	var patterns idSet
	for c, members := range components {
		var sh shape
		additional := false
		patterns.reset()
		for _, n := range members {
			s := g.nodes[n].schema
			if !refOnly(s) {
				sh = sh.with(ownShape(s))
				_, own := s.AdditionalProperties.(*jsonschema.Schema)
				additional = additional || own
				for _, p := range g.nodes[n].own {
					patterns.own = append(patterns.own, p.pattern)
				}
			}
			g.eachApplied(n, func(to int32) {
				g.spent++
				if component[to] == int32(c) {
					return
				}
				sh = sh.with(g.nodes[to].shape)
				additional = additional || g.nodes[to].additional
				patterns.add(g.nodes[to].patterns)
			})
		}
		patternSet, spent := patterns.set()
		g.spent += spent
		for _, n := range members {
			node := &g.nodes[n]
			node.shape, node.additional, node.patterns = sh, additional, patternSet
		}
		for _, n := range members {
			if g.nodes[n].read == n {
				g.nodes[n].restricts = g.restricts(n)
			}
		}
		if g.spent > g.bound {
			return false
		}
	}
	return true
}

// restricts reports whether node n's schema restricts the value it applies
// to to integer, by its own types, a schema it must pass or every branch of
// an alternative that can hold a number (holdsType), one at least: schemas
// off n's loop, of components already closed.
func (g *factsGatherer) restricts(n int32) bool {
	s := g.nodes[n].schema
	follow := func(to *jsonschema.Schema) bool {
		r := g.readOf(to)
		return r >= 0 && !g.onLoop(n, r) && g.nodes[r].restricts
	}
	if follow(s.Ref) || slices.ContainsFunc(s.AllOf, follow) {
		return true
	}
	if s.Types != nil {
		types := int(*s.Types)
		if types&integerTypeBit != 0 && types&numberTypeBit == 0 {
			return true
		}
	}
	for _, branches := range alternatives(s) {
		if everyNumberBranch(branches, follow) {
			return true
		}
	}
	return false
}

// makeAtoms gives each node its atom, numbered in the order of the nodes, and
// returns how many it numbered.
func (g *factsGatherer) makeAtoms() int {
	atoms := 0
	for n := range g.nodes {
		if node := &g.nodes[n]; node.read == int32(n) {
			atoms++
			node.atom = &formula{node: int32(n), held: node.restricts, id: atoms, tuple: node.shape.tuple, patterns: node.patterns}
		}
	}
	for n := range g.nodes {
		switch node := &g.nodes[n]; {
		case node.read < 0:
			node.atom = never
		case node.read != int32(n):
			node.atom = g.nodes[node.read].atom
		}
	}
	return atoms
}

// restrictionSteps works out the formula for a step from a value's formula
// into a member or an item, and keeps it for one call (moved), cut short past
// the call's budget, spent the call's units. A step from the formula of a
// schema that applies no other and holds no pattern of its own (plainStep) is
// not kept: stepped keeps only that it was taken, and each later time it is
// taken again with nothing spent (free), again counting those times and
// unpaid the units they cost. Such a step costs a look in stepped, at most
// stepRun slots and then a map, and into's answer, and a call spends the
// units it would if every step were kept, so what is kept changes no answer.
// formulas numbers the formulas it builds, past the facts' atoms, by whose
// numbers formulas are interned.
type restrictionSteps struct {
	facts         *restrictionFacts
	spent         *int
	budget        int
	formulas      int
	interned      map[string]*formula
	moved         map[formulaEdge]*formula
	down          map[nodeEdge]*formula
	stepped       stepSet
	free          bool
	unpaid, again int
	stack, kept   []*formula
	scratch       []byte
}

func newRestrictionSteps(facts *restrictionFacts, spent *int, budget int) *restrictionSteps {
	return &restrictionSteps{
		facts:    facts,
		spent:    spent,
		budget:   budget,
		formulas: facts.atoms,
		interned: make(map[string]*formula),
		moved:    make(map[formulaEdge]*formula),
		down:     make(map[nodeEdge]*formula),
	}
}

// over reports whether the call's steps passed its budget.
func (s *restrictionSteps) over() bool {
	return s.budget > 0 && *s.spent > s.budget
}

func (s *restrictionSteps) spend(units int) {
	if s.free {
		s.unpaid += units
		return
	}
	*s.spent += units
}

// push puts f on the stack terms are gathered on: each caller takes the
// terms above the length it found and cuts the stack back to it.
func (s *restrictionSteps) push(f *formula) {
	s.stack = append(s.stack, f)
}

// move returns the formula for the value one edge below a value f is the
// formula of, kept for the call.
func (s *restrictionSteps) move(f *formula, e edge) *formula {
	if f == never || s.over() {
		return never
	}
	if e.item >= 0 && e.item >= f.tuple {
		e.item = pastTuples
	}
	if step, ok := s.plainStep(f, e); ok {
		if !s.stepped.add(step) {
			s.again++
			s.free = true
			moved := s.into(f.node, e)
			s.free = false
			return moved
		}
		s.spend(1)
		return s.into(f.node, e)
	}
	key := formulaEdge{f, e}
	if moved, ok := s.moved[key]; ok {
		return moved
	}
	s.spend(1)
	var moved *formula
	if f.node >= 0 {
		moved = s.into(f.node, e)
	} else {
		base := len(s.stack)
		for _, t := range f.terms {
			s.push(s.move(t, e))
		}
		moved = s.join(f.all, s.stack[base:])
		s.stack = s.stack[:base]
	}
	s.moved[key] = moved
	return moved
}

// stepSet is a set of keys by open addressing, each slot a key's complement
// or zero for none, so a key of all ones is never added (plainStep), and at
// most three in four slots taken: about 8 bytes a key beside the 40 of a
// kept step's. A key's first slot comes from a hash seeded at random for each
// set (the halves of the key's 128-bit product with the seed, folded and
// mixed as fmix64 mixes), so the keys a call names cannot be chosen to share slots, and a key is
// looked for in at most stepRun slots: one that finds them all taken by
// other keys is kept in spill, a map, instead. probes counts the slots looked
// at, for the test that bounds them.
type stepSet struct {
	slots  []uint64
	n      int
	shift  uint
	seed   [2]uint64
	spill  map[uint64]struct{}
	probes int
}

// stepRun bounds the slots stepSet looks at for a key.
const stepRun = 32

// add adds key and reports whether it was not in the set already. A slot
// never empties until grow adds every key again, so a key that meets an
// empty slot among its first stepRun was never spilled.
func (h *stepSet) add(key uint64) bool {
	if 4*(h.n+1) > 3*len(h.slots) {
		h.grow()
	}
	key = ^key
	mask := uint64(len(h.slots) - 1)
	hi, lo := bits.Mul64(key^h.seed[0], h.seed[1])
	x := hi ^ lo
	x = (x ^ x>>33) * 0xff51afd7ed558ccd
	x = (x ^ x>>33) * 0xc4ceb9fe1a85ec53
	x ^= x >> 33
	i := x >> h.shift
	for range stepRun {
		h.probes++
		switch h.slots[i] {
		case 0:
			h.slots[i] = key
			h.n++
			return true
		case key:
			return false
		}
		i = (i + 1) & mask
	}
	if _, ok := h.spill[key]; ok {
		return false
	}
	if h.spill == nil {
		h.spill = make(map[uint64]struct{})
	}
	h.spill[key] = struct{}{}
	h.n++
	return true
}

// grow doubles the slots, 64 at first, when it also draws the seed, and
// adds the keys again, those spilled too.
func (h *stepSet) grow() {
	if h.slots == nil {
		h.seed = [2]uint64{rand.Uint64(), rand.Uint64() | 1}
	}
	old, spilled := h.slots, h.spill
	h.slots = make([]uint64, max(64, 2*len(old)))
	h.shift = uint(64 - bits.TrailingZeros(uint(len(h.slots))))
	h.n, h.spill = 0, nil
	for _, k := range old {
		if k != 0 {
			h.add(^k)
		}
	}
	for k := range spilled {
		h.add(^k)
	}
}

// plainStep returns stepped's key for a step by e from f, the formula of a
// schema that applies no other and holds no pattern of its own, into a named
// member or an item: the formula's number above the edge's. It reports false
// for any other step, and for a number or an item too large for the key,
// which move then keeps. Such a schema's step into takes at once, so taking
// it again costs a look in stepped (at most stepRun slots, then a map) and a
// look in its properties.
func (s *restrictionSteps) plainStep(f *formula, e edge) (uint64, bool) {
	if f.node < 0 || e.class != nil || f.id < 0 || uint64(f.id) >= math.MaxUint32 {
		return 0, false
	}
	if node := &s.facts.nodes[f.node]; appliesAny(node.schema) || len(node.own) > 0 {
		return 0, false
	}
	var to uint64
	switch {
	case e.item == pastTuples:
		to = math.MaxUint32
	case e.item >= 0:
		if e.item >= math.MaxInt32 {
			return 0, false
		}
		to = 1<<31 | uint64(e.item)
	default:
		to = uint64(uint32(e.name))
	}
	return uint64(f.id)<<32 | to, true
}

// into returns the formula for the member or item e steps into of a value
// node n's schema applies to: never at once when its schemas hold nothing
// an item, a key no schema names, or a named key, can step into, else
// below's.
func (s *restrictionSteps) into(n int32, e edge) *formula {
	node := &s.facts.nodes[n]
	switch {
	case e.item >= 0:
		if !node.shape.items {
			return never
		}
	case e.class != nil:
		if !node.additional && !s.matchesAny(e, node.patterns) {
			return never
		}
	case !node.additional && len(node.patterns) == 0 && !appliesAny(node.schema):
		if _, ok := node.schema.Properties[s.facts.nameList[e.name]]; !ok {
			return never
		}
	}
	return s.below(n, e)
}

// matchesAny reports whether the keys of e match one of patterns.
func (s *restrictionSteps) matchesAny(e edge, patterns []int32) bool {
	for _, p := range patterns {
		if s.matches(e, p) {
			return true
		}
	}
	return false
}

// matches reports whether the keys of e, a member's edge, match pattern, a
// unit for a named key's.
func (s *restrictionSteps) matches(e edge, pattern int32) bool {
	if e.class != nil {
		_, found := slices.BinarySearch(e.class.matched, pattern)
		return found
	}
	s.spend(1)
	return s.facts.patterns[pattern].MatchString(s.facts.nameList[e.name])
}

// below returns the formula for the member or item e steps into of a value
// node n's schema applies to: the schemas it applies to it, and those that
// schemas it must pass, or every branch of an alternative the value can pass
// by its type (holdsType: an object at a member, an array at an item), apply;
// kept for the call when more than one keyword leads to n.
func (s *restrictionSteps) below(n int32, e edge) *formula {
	if s.over() {
		return never
	}
	node := &s.facts.nodes[n]
	if e.item >= 0 && e.item >= node.shape.tuple {
		e.item = pastTuples
	}
	key := nodeEdge{n, e}
	if f, ok := s.down[key]; ok && node.references > 1 {
		return f
	}
	s.spend(1)
	schema := node.schema
	base := len(s.stack)
	s.push(s.follow(n, schema.Ref, e))
	if e.item < 0 {
		named := false
		if e.class == nil {
			if sub, ok := schema.Properties[s.facts.nameList[e.name]]; ok {
				s.push(s.facts.atomOf(sub))
				named = true
			}
		}
		for _, p := range node.own {
			if s.matches(e, p.pattern) {
				s.push(s.facts.nodes[p.node].atom)
				named = true
			}
		}
		if sub, ok := schema.AdditionalProperties.(*jsonschema.Schema); ok && !named {
			s.push(s.facts.atomOf(sub))
		}
	} else {
		switch items := schema.Items.(type) {
		case *jsonschema.Schema:
			s.push(s.facts.atomOf(items))
		case []*jsonschema.Schema:
			if e.item < len(items) {
				s.push(s.facts.atomOf(items[e.item]))
			} else if sub, ok := schema.AdditionalItems.(*jsonschema.Schema); ok {
				s.push(s.facts.atomOf(sub))
			}
		}
		if e.item < len(schema.PrefixItems) {
			s.push(s.facts.atomOf(schema.PrefixItems[e.item]))
		} else {
			s.push(s.facts.atomOf(schema.Items2020))
		}
	}
	if mixins := s.facts.mixins[n]; e.item < 0 && e.class == nil && mixins != nil {
		for _, sub := range mixins.others {
			s.push(s.follow(n, sub, e))
		}
		for _, sub := range mixins.naming[s.facts.nameList[e.name]] {
			s.push(s.follow(n, sub, e))
		}
	} else {
		for _, sub := range schema.AllOf {
			s.push(s.follow(n, sub, e))
		}
	}
	holds := objectTypeBit
	if e.item >= 0 {
		holds = arrayTypeBit
	}
	for _, branches := range alternatives(schema) {
		if len(branches) == 0 {
			continue
		}
		mark := len(s.stack)
		for _, branch := range branches {
			if !holdsType(branch, holds) {
				continue
			}
			t := s.follow(n, branch, e)
			if t == never {
				s.stack = s.stack[:mark]
				break
			}
			s.push(t)
		}
		each := never
		if len(s.stack) > mark {
			each = s.join(true, s.stack[mark:])
		}
		s.stack = append(s.stack[:mark], each)
	}
	f := s.join(false, s.stack[base:])
	s.stack = s.stack[:base]
	if node.references > 1 {
		s.down[key] = f
	}
	return f
}

// mixinsIndexed is the length past which a schema's allOf is indexed
// (mixinIndex) for the steps into a named member.
const mixinsIndexed = 8

// mixinIndex sorts the allOf of a schema for the steps into a named member:
// naming holds, by name, each member that applies no schema, holds neither
// additionalProperties nor a pattern, and names the key under properties;
// others every member that is not such a schema. One that is, and does not
// name the key, leads into nothing (never), so a step skips it.
type mixinIndex struct {
	others []*jsonschema.Schema
	naming map[string][]*jsonschema.Schema
}

// indexMixins gathers the mixinIndex of the allOf of each schema the walk
// reads whose allOf is longer than mixinsIndexed, a unit per member and per
// name a member names, and reports whether gathering stayed within its
// bound.
func (g *factsGatherer) indexMixins() bool {
	g.mixins = make(map[int32]*mixinIndex)
	for n := range g.nodes {
		schema := g.nodes[n].schema
		if g.nodes[n].read != int32(n) || len(schema.AllOf) <= mixinsIndexed {
			continue
		}
		m := &mixinIndex{naming: make(map[string][]*jsonschema.Schema)}
		for _, sub := range schema.AllOf {
			g.spent++
			r := g.readOf(sub)
			if r < 0 {
				continue
			}
			node := &g.nodes[r]
			if node.additional || len(node.patterns) > 0 || appliesAny(node.schema) {
				m.others = append(m.others, sub)
				continue
			}
			g.spent += len(node.schema.Properties)
			for name := range node.schema.Properties {
				m.naming[name] = append(m.naming[name], sub)
			}
		}
		g.mixins[int32(n)] = m
		if g.spent > g.bound {
			return false
		}
	}
	return true
}

// appliesAny reports whether schema applies another to the value it applies
// to, by $ref, allOf, anyOf, oneOf, then or else.
func appliesAny(schema *jsonschema.Schema) bool {
	if schema.Ref != nil || len(schema.AllOf) > 0 {
		return true
	}
	for _, branches := range alternatives(schema) {
		if len(branches) > 0 {
			return true
		}
	}
	return false
}

// follow returns into for to, a schema node from's schema applies by $ref,
// allOf, anyOf, oneOf, then or else, or never when the two lie on one loop.
func (s *restrictionSteps) follow(from int32, to *jsonschema.Schema, e edge) *formula {
	r := s.facts.readOf(to)
	if r < 0 || s.facts.onLoop(from, r) {
		return never
	}
	return s.into(r, e)
}

// join returns the formula over terms, all of them or one (gatherTerms);
// equal formulas are one (interned); never once the call is over its budget.
func (s *restrictionSteps) join(all bool, terms []*formula) *formula {
	if s.over() {
		return never
	}
	kept, decided := gatherTerms(s.kept[:0], all, terms)
	s.kept = kept
	if decided != nil {
		return decided
	}
	s.spend(len(kept))
	s.scratch = joinKey(s.scratch[:0], all, kept)
	if f, ok := s.interned[string(s.scratch)]; ok {
		return f
	}
	s.formulas++
	f := newFormula(all, kept, s.formulas)
	s.spend(len(f.patterns))
	s.interned[string(s.scratch)] = f
	return f
}

// restrictionWalk is one floatArguments call's walk over facts: a unit of
// work per value's formula moved, its steps worked out by steps, with the
// classes of the keys no schema names it met. budget bounds its work, zero
// for no bound.
type restrictionWalk struct {
	facts         *restrictionFacts
	budget, spent int
	steps         *restrictionSteps
	classes       map[string]*patternClass
	matched       []int32
	scratch       []byte
}

// edge is a step as it is remembered: into the member called the name
// numbered name, a key some schema names under properties; into a member of
// class, a key no schema names; or, when item is not negative, into the
// item at that index, pastTuples for one past every tuple the schemas reach.
type edge struct {
	name  int32
	item  int
	class *patternClass
}

// pastTuples is the index of an item past every tuple.
const pastTuples = int(^uint(0) >> 1)

// patternClass is a class of member keys no schema names under properties
// and no schema a value's formula reaches tells apart: those that match the
// patterns matched, in the order of their ids, of the patterns that formula
// holds. A walk keeps each once (restrictionWalk.classes), so within a call
// a class is one pointer; no call shares one.
type patternClass struct {
	matched []int32
}

type formulaEdge struct {
	f *formula
	e edge
}

type nodeEdge struct {
	node int32
	e    edge
}

// over reports whether the walk did more work than its budget.
func (w *restrictionWalk) over() bool {
	return w.budget > 0 && w.spent > w.budget
}

// floats is floatArguments for value, to which the schemas f holds apply.
func (w *restrictionWalk) floats(value any, f *formula) (any, bool) {
	switch v := value.(type) {
	case json.Number:
		if !w.holdsFor(f) {
			if fl, exact := numberAsFloat(string(v)); !exact {
				return fl, true
			}
		}
	case map[string]any:
		var floats map[string]any
		for key, member := range v {
			if !holdsInexactNumber(member) {
				continue
			}
			next := never
			if f != never {
				next = w.move(f, w.memberEdge(f, key))
			}
			if fl, ok := w.floats(member, next); ok {
				if floats == nil {
					floats = maps.Clone(v)
				}
				floats[key] = fl
			}
		}
		if floats != nil {
			return floats, true
		}
	case []any:
		var floats []any
		for i, item := range v {
			if !holdsInexactNumber(item) {
				continue
			}
			if fl, ok := w.floats(item, w.move(f, edge{name: -1, item: i})); ok {
				if floats == nil {
					floats = slices.Clone(v)
				}
				floats[i] = fl
			}
		}
		if floats != nil {
			return floats, true
		}
	}
	return value, false
}

// memberEdge returns the edge into the member called key of a value f is
// the formula of: the key's name when some schema names it, else the class
// of the keys that match the same of the patterns f's schemas hold.
func (w *restrictionWalk) memberEdge(f *formula, key string) edge {
	if name, ok := w.facts.names[key]; ok {
		return edge{name: name, item: -1}
	}
	matched := w.matched[:0]
	for _, p := range f.patterns {
		if w.facts.patterns[p].MatchString(key) {
			matched = append(matched, p)
		}
	}
	w.matched = matched
	id := w.scratch[:0]
	for _, p := range matched {
		id = binary.AppendUvarint(id, uint64(p))
	}
	w.scratch = id
	c, ok := w.classes[string(id)]
	if !ok {
		c = &patternClass{matched: slices.Clone(matched)}
		if w.classes == nil {
			w.classes = make(map[string]*patternClass)
		}
		w.classes[string(id)] = c
	}
	return edge{name: -1, item: -1, class: c}
}

// move returns the formula for the value one edge below a value f is the
// formula of, a unit of the walk's work, worked out by the walk's steps on
// first use, a unit per schema stepped into, per pattern tried and per term
// of a formula built.
func (w *restrictionWalk) move(f *formula, e edge) *formula {
	if f == never || w.over() {
		return never
	}
	w.spent++
	if w.steps == nil {
		w.steps = newRestrictionSteps(w.facts, &w.spent, w.budget)
	}
	return w.steps.move(f, e)
}

// holdsFor reports whether f holds: whether the schemas it is the formula of
// restrict the value to integer.
func (w *restrictionWalk) holdsFor(f *formula) bool {
	return f.held && !w.over()
}

// thenElse returns then and else of schema, and whether it has if, then and
// else alike, the alternative they form.
func thenElse(schema *jsonschema.Schema) ([2]*jsonschema.Schema, bool) {
	if schema.If == nil || schema.Then == nil || schema.Else == nil {
		return [2]*jsonschema.Schema{}, false
	}
	return [2]*jsonschema.Schema{schema.Then, schema.Else}, true
}

// alternatives returns the alternatives of schema: anyOf, oneOf, and then
// and else (thenElse), each empty when schema has none.
func alternatives(schema *jsonschema.Schema) [3][]*jsonschema.Schema {
	var te []*jsonschema.Schema
	if branches, ok := thenElse(schema); ok {
		te = branches[:]
	}
	return [3][]*jsonschema.Schema{schema.AnyOf, schema.OneOf, te}
}

// everyNumberBranch reports whether some branch can hold a number
// (holdsType) and every one that can is restricted.
func everyNumberBranch(branches []*jsonschema.Schema, restricted func(*jsonschema.Schema) bool) bool {
	some := false
	for _, b := range branches {
		if !holdsType(b, numberTypeBit|integerTypeBit) {
			continue
		}
		if !restricted(b) {
			return false
		}
		some = true
	}
	return some
}

// holdsType reports whether a value schema passes can be of a type whose
// bit kinds holds: false only when the type the validator reads of it lists
// none of them, so no such value passes it. A schema that is its $ref alone
// (refOnly) is read as that $ref alone: v6.0.3 compiles no type beside $ref
// before draft 2019-09, so the test guards against a compiler that keeps one
// the validator ignores.
func holdsType(schema *jsonschema.Schema, kinds int) bool {
	if schema.Types == nil || refOnly(schema) {
		return true
	}
	types := int(*schema.Types)
	return types == 0 || types&kinds != 0
}

// refOnly reports whether schema is its $ref alone, as the validator takes
// a schema with $ref before draft 2019-09: no keyword beside it applies.
func refOnly(schema *jsonschema.Schema) bool {
	return schema.Ref != nil && schema.DraftVersion < 2019
}

// alias reports whether schema has a $ref and no other keyword the walk
// reads: refOnly, or no types, properties, items, allOf, anyOf, oneOf, or
// if, then and else alike (thenElse).
func alias(schema *jsonschema.Schema) bool {
	if schema.Ref == nil {
		return false
	}
	if refOnly(schema) {
		return true
	}
	_, additional := schema.AdditionalProperties.(*jsonschema.Schema)
	_, additionalItems := schema.AdditionalItems.(*jsonschema.Schema)
	_, te := thenElse(schema)
	return schema.Types == nil && len(schema.Properties) == 0 && len(schema.PatternProperties) == 0 && !additional &&
		schema.Items == nil && !additionalItems && len(schema.PrefixItems) == 0 && schema.Items2020 == nil &&
		len(schema.AllOf) == 0 && len(schema.AnyOf) == 0 && len(schema.OneOf) == 0 && !te
}

// eachApplied calls fn with each schema that schema applies to the value it
// applies to, nil ones too: $ref, and, unless refOnly, every allOf, anyOf
// and oneOf member, then and else (thenElse).
func eachApplied(schema *jsonschema.Schema, fn func(*jsonschema.Schema)) {
	fn(schema.Ref)
	if refOnly(schema) {
		return
	}
	for _, list := range [...][]*jsonschema.Schema{schema.AllOf, schema.AnyOf, schema.OneOf} {
		for _, sub := range list {
			fn(sub)
		}
	}
	if te, ok := thenElse(schema); ok {
		fn(te[0])
		fn(te[1])
	}
}

// holdsInexactNumber reports whether value, a validator tree, holds a number
// whose float64 is not its literal's value (numberAsFloat).
func holdsInexactNumber(value any) bool {
	switch v := value.(type) {
	case json.Number:
		_, exact := numberAsFloat(string(v))
		return !exact
	case []any:
		return slices.ContainsFunc(v, holdsInexactNumber)
	case map[string]any:
		for _, member := range v {
			if holdsInexactNumber(member) {
				return true
			}
		}
	}
	return false
}

// numberAsFloat returns the float64 nearest literal, a JSON number, as
// encoding/json and the getters read it, and whether it is literal's value,
// which is then judged as written. One past a float64's range, which the
// call's decode refuses, is judged as written too.
func numberAsFloat(literal string) (float64, bool) {
	f, err := strconv.ParseFloat(literal, 64)
	if err != nil {
		return 0, true
	}
	var buf [32]byte
	return f, sameDecimal(decimalOf(literal), decimalOf(strconv.AppendFloat(buf[:0], f, 'e', -1, 64)))
}

// decimal is a number written in decimal, s, read as sign × 0.d × 10^exp,
// where d is the digits of s from first to last, its first and last
// significant ones, skipping a point; zero has none.
type decimal[T string | []byte] struct {
	s           T
	first, last int
	exp         int
	neg, zero   bool
}

// decimalOf reads s, a JSON number or strconv's 'e' format of one.
func decimalOf[T string | []byte](s T) decimal[T] {
	d := decimal[T]{s: s, first: -1}
	end := len(s)
	exp := 0
	for i := 0; i < len(s); i++ {
		if s[i] == 'e' || s[i] == 'E' {
			end = i
			exp = exponentOf(s[i+1:])
			break
		}
	}
	point := end
	for i := 0; i < end; i++ {
		switch c := s[i]; {
		case c == '-':
			d.neg = true
		case c == '.':
			point = i
		case '1' <= c && c <= '9':
			if d.first < 0 {
				d.first = i
			}
			d.last = i
		}
	}
	if d.first < 0 {
		d.zero = true
		return d
	}
	if d.first < point {
		d.exp = exp + point - d.first
	} else {
		d.exp = exp - (d.first - point - 1)
	}
	return d
}

// exponentOf reads s, a decimal exponent with an optional sign, held within
// a million either way: a call's numbers are refused past a scale of 1,100
// before they are judged (argumentsPastBounds).
func exponentOf[T string | []byte](s T) int {
	neg := false
	if len(s) > 0 && (s[0] == '-' || s[0] == '+') {
		neg = s[0] == '-'
		s = s[1:]
	}
	exp := 0
	for i := 0; i < len(s) && exp < 1_000_000; i++ {
		exp = exp*10 + int(s[i]-'0')
	}
	if neg {
		return -exp
	}
	return exp
}

// sameDecimal reports whether a and b are the same number.
func sameDecimal[A, B string | []byte](a decimal[A], b decimal[B]) bool {
	if a.zero || b.zero {
		return a.zero && b.zero
	}
	if a.neg != b.neg || a.exp != b.exp {
		return false
	}
	i, j := a.first, b.first
	for {
		for i <= a.last && a.s[i] == '.' {
			i++
		}
		for j <= b.last && b.s[j] == '.' {
			j++
		}
		if i > a.last || j > b.last {
			return i > a.last && j > b.last
		}
		if a.s[i] != b.s[j] {
			return false
		}
		i++
		j++
	}
}
