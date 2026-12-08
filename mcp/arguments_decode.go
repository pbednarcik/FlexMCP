package mcp

import "github.com/pbednarcik/flexmcp/internal/argsdecode"

// argumentDecoders keeps the decoders that read a tool call's arguments
// between requests. They are not [metaDecoders]: argument values are new on
// each call more often than a _meta's, and in a decoder of their own they do
// not push out the strings a client repeats in every _meta.
var argumentDecoders decoderPool

// numberDecoders keep the decoders that read a tool call's arguments for the
// input validator, every number kept as the json.Number of its literal.
var numberDecoders = decoderPool{numbers: true}

func init() { argsdecode.Numbers = decodeArgumentsNumbers }

// decodeArgumentsNumbers reads data, a tool call's arguments, in one pass into
// the value jsonschema.UnmarshalJSON builds, a json.Decoder with UseNumber
// that refuses trailing data: every number the json.Number of its literal as
// sent, an object a map whose last duplicate name wins, an array a slice, an
// empty one not nil. It reports whether it could, giving up on what
// decodeArgumentsFast gives up on except a number out of a float64's range,
// which a json.Number holds.
func decodeArgumentsNumbers(data []byte) (any, bool) {
	if len(data) > maxFastInput {
		return nil, false
	}
	d := numberDecoders.get()
	value, ok := d.decodeArguments(data)
	numberDecoders.put(d)
	return value, ok
}

// decodeArgumentsFast reads data, a tool call's arguments, in one pass into
// the value json.Unmarshal into an any builds, and reports whether it could.
// It gives up on any input it cannot settle exactly as encoding/json does:
// trailing data, a syntax error, nesting past the decoder's limit, invalid
// UTF-8 or an escape it cannot read, a number out of range, or an input
// longer than maxFastInput.
func decodeArgumentsFast(data []byte) (any, bool) {
	value, _, ok := decodeArgumentsNoting(data)
	return value, ok
}

// decodeArgumentsNoting reads data as decodeArgumentsFast does and reports,
// besides, whether an object in it named a member twice, as namesRepeat
// answers for text it could read.
func decodeArgumentsNoting(data []byte) (value any, repeated, ok bool) {
	if len(data) > maxFastInput {
		return nil, false, false
	}
	d := argumentDecoders.get()
	value, ok = d.decodeArguments(data)
	repeated = d.repeated
	argumentDecoders.put(d)
	return value, repeated, ok
}

// decodeArguments reads data as decodeArgumentsFast does, with d, and lets go
// of data whether or not it could.
func (d *valueDecoder) decodeArguments(data []byte) (any, bool) {
	d.start(data)
	value, ok := d.value()
	ok = ok && d.end()
	d.finish()
	if !ok {
		return nil, false
	}
	return value, true
}
