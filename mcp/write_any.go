package mcp

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"math"
	"slices"
)

// writeAnyDepth is the deepest an object or array is written member by
// member by writeAny; below it MarshalEncode writes the rest and finds a
// cycle, so a cyclic tree fails as json.Marshal fails it, on the cycle, not
// on its depth.
const writeAnyDepth = 64

// writeAny writes v into enc, which encodes as json.Marshal does
// (encodesAsMarshal), as MarshalEncode would write it. The map[string]any
// and []any trees of schemas, structured content and notification params
// are written as tokens, with their strings, booleans, nulls, ints and
// finite floats: MarshalEncode copies each such value to the heap to
// address it. Every other value is written by MarshalEncode.
func writeAny(enc *jsontext.Encoder, v any) error {
	if enc.StackDepth() >= writeAnyDepth {
		return jsonv2.MarshalEncode(enc, v)
	}
	switch v := v.(type) {
	case nil:
		return enc.WriteToken(jsontext.Null)
	case bool:
		return enc.WriteToken(jsontext.Bool(v))
	case int:
		return enc.WriteToken(jsontext.Int(int64(v)))
	case int64:
		return enc.WriteToken(jsontext.Int(v))
	case float64:
		// encoding/json and the token write a finite float the same way;
		// NaN and the infinities are left to MarshalEncode, for its error.
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			return enc.WriteToken(jsontext.Float(v))
		}
	case string:
		// A string token is escaped by enc's own options, HTML, U+2028 and
		// U+2029 and invalid UTF-8 included; enc encodes as json.Marshal
		// does, so those are the options MarshalEncode escapes it by.
		return enc.WriteToken(jsontext.String(v))
	case map[string]any:
		return writeObjectAny(enc, v)
	case []any:
		if v == nil {
			return enc.WriteToken(jsontext.Null)
		}
		if err := enc.WriteToken(jsontext.BeginArray); err != nil {
			return err
		}
		for _, item := range v {
			if err := writeAny(enc, item); err != nil {
				return err
			}
		}
		return enc.WriteToken(jsontext.EndArray)
	}
	return jsonv2.MarshalEncode(enc, v)
}

// writeObjectAny is writeAny for an object: its members in the order
// json.Marshal gives a map's keys, sorted as Go strings, and a nil map as
// null.
func writeObjectAny(enc *jsontext.Encoder, m map[string]any) error {
	if m == nil {
		return enc.WriteToken(jsontext.Null)
	}
	// Most objects a schema or structured content holds have a few members:
	// their keys fit on the stack.
	var fixed [8]string
	keys := fixed[:0]
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	for _, key := range keys {
		if err := writeMetaName(enc, key); err != nil {
			return err
		}
		if err := writeAny(enc, m[key]); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndObject)
}
