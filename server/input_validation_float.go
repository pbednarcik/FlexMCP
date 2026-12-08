package server

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// A number a schema types as number binds, into a float64 field or through
// GetFloat, as the float64 nearest its literal, which can lie past a bound the
// literal is within: 1e-400 binds 0, 0.99999999999999999999 binds 1. Such a
// number is judged both as written, which a field of another type binds, and
// as that float64 (floatArguments). An integer is judged as written alone:
// one past 2^53 binds whole into an integer field.

// numberTypeBit and integerTypeBit are the bits jsonschema.Types holds for
// the types number and integer, which it exports no test for.
var numberTypeBit, integerTypeBit = typeBit("number"), typeBit("integer")

// typeBit returns the bit jsonschema.Types holds for the type called name.
func typeBit(name string) int {
	var types jsonschema.Types
	types.Add(name)
	return int(types)
}

// floatArguments returns value, a validator tree that compiled passed, with
// every number in it that a schema of compiled types as number, and none
// restricts to integer, as the float64 nearest its literal, and whether
// there was a number whose float64 is not its literal's value there; value
// is left as it is. A tree whose every number is its float64's value, as
// every one a float64 was encoded to is, is left after one pass over it, in
// which nothing is allocated.
func floatArguments(compiled *jsonschema.Schema, value any) (any, bool) {
	if !holdsInexactNumber(value) {
		return value, false
	}
	return floatArgumentsAt(value, applyingSchemas(nil, compiled))
}

// floatArgumentsAt is floatArguments for value judged by schemas, every
// schema that applies to it.
func floatArgumentsAt(value any, schemas []*jsonschema.Schema) (any, bool) {
	switch v := value.(type) {
	case json.Number:
		if typedAsNumber(schemas) {
			if f, exact := numberAsFloat(string(v)); !exact {
				return f, true
			}
		}
	case map[string]any:
		var floats map[string]any
		for key, member := range v {
			if !holdsInexactNumber(member) {
				continue
			}
			var subs []*jsonschema.Schema
			for _, s := range schemas {
				subs = memberSchemas(subs, s, key)
			}
			if f, ok := floatArgumentsAt(member, subs); ok {
				if floats == nil {
					floats = maps.Clone(v)
				}
				floats[key] = f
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
			var subs []*jsonschema.Schema
			for _, s := range schemas {
				subs = itemSchemas(subs, s, i)
			}
			if f, ok := floatArgumentsAt(item, subs); ok {
				if floats == nil {
					floats = slices.Clone(v)
				}
				floats[i] = f
			}
		}
		if floats != nil {
			return floats, true
		}
	}
	return value, false
}

// typedAsNumber reports whether schemas, every schema that applies to a
// value, type it as number, one listing number among its types, and none
// restricts it to integer, listing integer and not number. A value no schema
// types is not.
func typedAsNumber(schemas []*jsonschema.Schema) bool {
	number := false
	for _, s := range schemas {
		if s.Types == nil {
			continue
		}
		types := int(*s.Types)
		if types&integerTypeBit != 0 && types&numberTypeBit == 0 {
			return false
		}
		number = number || types&numberTypeBit != 0
	}
	return number
}

// applyingSchemas adds to into s, a compiled schema, and every schema it
// applies to the same value as itself, through references, allOf, anyOf,
// oneOf, if, then, else and dependent schemas, each once. A dynamic or
// recursive reference is taken where it was compiled to point. not is left
// out: what it types, the value must not be.
func applyingSchemas(into []*jsonschema.Schema, s *jsonschema.Schema) []*jsonschema.Schema {
	if s == nil || slices.Contains(into, s) {
		return into
	}
	into = append(into, s)
	for _, sub := range []*jsonschema.Schema{s.Ref, s.RecursiveRef, s.If, s.Then, s.Else} {
		into = applyingSchemas(into, sub)
	}
	if s.DynamicRef != nil {
		into = applyingSchemas(into, s.DynamicRef.Ref)
	}
	for _, list := range [][]*jsonschema.Schema{s.AllOf, s.AnyOf, s.OneOf} {
		for _, sub := range list {
			into = applyingSchemas(into, sub)
		}
	}
	for _, sub := range s.DependentSchemas {
		into = applyingSchemas(into, sub)
	}
	for _, dependency := range s.Dependencies {
		if sub, ok := dependency.(*jsonschema.Schema); ok {
			into = applyingSchemas(into, sub)
		}
	}
	return into
}

// memberSchemas adds to into the schemas s, which applies to an object,
// applies to its member called key: by properties and patternProperties, else
// by additionalProperties, and unevaluatedProperties, which is taken as
// applying to every member s itself does not name.
func memberSchemas(into []*jsonschema.Schema, s *jsonschema.Schema, key string) []*jsonschema.Schema {
	named := false
	if sub, ok := s.Properties[key]; ok {
		into = applyingSchemas(into, sub)
		named = true
	}
	for pattern, sub := range s.PatternProperties {
		if pattern.MatchString(key) {
			into = applyingSchemas(into, sub)
			named = true
		}
	}
	if named {
		return into
	}
	if sub, ok := s.AdditionalProperties.(*jsonschema.Schema); ok {
		into = applyingSchemas(into, sub)
	}
	return applyingSchemas(into, s.UnevaluatedProperties)
}

// itemSchemas adds to into the schemas s, which applies to an array, applies
// to its item at i: by prefixItems and items, or by items and
// additionalItems before draft 2020-12, and by contains and
// unevaluatedItems, which are taken as applying to every item.
func itemSchemas(into []*jsonschema.Schema, s *jsonschema.Schema, i int) []*jsonschema.Schema {
	switch items := s.Items.(type) {
	case *jsonschema.Schema:
		into = applyingSchemas(into, items)
	case []*jsonschema.Schema:
		if i < len(items) {
			into = applyingSchemas(into, items[i])
		} else if sub, ok := s.AdditionalItems.(*jsonschema.Schema); ok {
			into = applyingSchemas(into, sub)
		}
	}
	if i < len(s.PrefixItems) {
		into = applyingSchemas(into, s.PrefixItems[i])
	} else {
		into = applyingSchemas(into, s.Items2020)
	}
	into = applyingSchemas(into, s.Contains)
	return applyingSchemas(into, s.UnevaluatedItems)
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
