package mcp

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"unicode/utf8"
)

// namesRepeat keeps the names of at most maxOpenNames members of the objects
// open at one point of its walk, and follows at most maxOpenObjects objects
// nested; past either it leaves the question to jsontext.
const (
	maxOpenNames   = 64
	maxOpenObjects = 32
)

// repeatOptions make jsontext refuse a name an object holds twice, compared
// after its escapes are decoded, and nothing a decode accepts besides.
var repeatOptions = jsonv2.JoinOptions(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(false))

// namesRepeat reports whether an object in data, JSON text, names a member
// twice. json.Unmarshal merges a member sent twice whose value is an object
// into the one struct field, map or pointer, where its decode into an any,
// which validation, the getters and the header check read, keeps the last
// whole. A name with invalid UTF-8 counts as repeated, since the decode
// replaces its bytes and two such names can decode alike. It walks data once
// and allocates nothing; a name with an escape, an object with many names or
// deep nesting is left to jsontext. Text that is not JSON answers false, for
// the bind to report.
func namesRepeat(data []byte) bool {
	var names [maxOpenNames]struct{ start, end int }
	var opens [maxOpenObjects]int
	count, depth := 0, 0
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '{':
			if depth == maxOpenObjects {
				return !jsontext.Value(data).IsValid(repeatOptions)
			}
			opens[depth] = count
			depth++
		case '}':
			if depth == 0 {
				return false
			}
			depth--
			count = opens[depth]
		case '"':
			start := i + 1
			end, escaped, ascii := stringEnd(data, start)
			i = end
			if depth == 0 || !followedByColon(data, end+1) {
				continue
			}
			name := data[start:end]
			if escaped {
				return !jsontext.Value(data).IsValid(repeatOptions)
			}
			if !ascii && !utf8.Valid(name) {
				return true
			}
			for _, prior := range names[opens[depth-1]:count] {
				if string(data[prior.start:prior.end]) == string(name) {
					return true
				}
			}
			if count == maxOpenNames {
				return !jsontext.Value(data).IsValid(repeatOptions)
			}
			names[count] = struct{ start, end int }{start, end}
			count++
		}
	}
	return false
}

// stringEnd returns the index of the quote that ends the string whose text
// starts at data[start], len(data) when none does, whether the text holds an
// escape and whether it is all ASCII.
func stringEnd(data []byte, start int) (end int, escaped, ascii bool) {
	ascii = true
	for i := start; i < len(data); i++ {
		switch c := data[i]; {
		case c == '"':
			return i, escaped, ascii
		case c == '\\':
			escaped = true
			i++
		case c >= utf8.RuneSelf:
			ascii = false
		}
	}
	return len(data), escaped, ascii
}

// followedByColon reports whether the first byte from data[i] on that is not
// white space is a colon: the string before it is a member name.
func followedByColon(data []byte, i int) bool {
	for ; i < len(data); i++ {
		switch data[i] {
		case ' ', '\t', '\n', '\r':
		case ':':
			return true
		default:
			return false
		}
	}
	return false
}

// decodeLast decodes data, JSON text, into the value json.Unmarshal into an
// any builds, the last of each repeated member whole, except that a number
// stays a json.Number of its literal: encoded again it reads as written, so a
// number past 2^53 binds as exact as from data itself.
func decodeLast(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}
	// A decoder stops after one value, where json.Unmarshal refuses the rest.
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("invalid text after the arguments' JSON value")
	}
	return decoded, nil
}
