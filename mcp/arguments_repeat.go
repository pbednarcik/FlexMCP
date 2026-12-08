package mcp

import (
	"bytes"
	"cmp"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"hash/maphash"
	"io"
	"math"
	"slices"
	"unicode/utf8"
)

// namesRepeat keeps the names of at most maxOpenNames members of the objects
// open at one point of its walk, and follows at most maxOpenObjects objects
// nested; past either it leaves the question to namesRepeatLarge.
const (
	maxOpenNames   = 64
	maxOpenObjects = 32
)

// namesRepeatLarge allocates nothing for at most maxLargeNames names open,
// maxLargeObjects objects nested and maxLargeUnquoted bytes of names that
// needed decoding; past them its arrays grow on the heap.
const (
	maxLargeNames    = 256
	maxLargeObjects  = 64
	maxLargeUnquoted = 2 << 10
)

// repeatOptions make jsontext refuse a name an object holds twice, compared
// after its escapes are decoded, and nothing a decode accepts besides.
var repeatOptions = jsonv2.JoinOptions(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(false))

// validOptions make jsontext refuse what repeatOptions refuse but a name held
// twice; it checks them without allocating.
var validOptions = jsonv2.JoinOptions(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))

// repeatState is what a decode noted of a member named twice in the bytes it
// read: nothing (repeatUnknown, the zero value), none, or one found.
type repeatState uint8

const (
	repeatUnknown repeatState = iota
	repeatNone
	repeatFound
)

// repeatScan is the scan a bind runs on bytes no decode noted, a variable so
// that a test can count the scans.
var repeatScan = namesRepeat

// namesRepeat reports whether an object in data, JSON text, names a member
// twice. json.Unmarshal merges a member sent twice whose value is an object
// into the one struct field, map or pointer, where its decode into an any,
// which validation, the getters and the header check read, keeps the last
// whole. A name with invalid UTF-8 counts as repeated, since the decode
// replaces its bytes and two such names can decode alike. It walks data once
// and allocates nothing; a name with an escape, an object with many names or
// deep nesting is left to namesRepeatLarge. Text that is not JSON answers
// false, for the bind to report.
func namesRepeat(data []byte) bool {
	var names [maxOpenNames]struct{ start, end int }
	var opens [maxOpenObjects]int
	count, depth := 0, 0
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '{':
			if depth == maxOpenObjects {
				return namesRepeatLarge(data)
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
				return namesRepeatLarge(data)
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
				return namesRepeatLarge(data)
			}
			names[count] = struct{ start, end int }{start, end}
			count++
		}
	}
	return false
}

// nameSpan is a member name of an open object, as decoded: data[start:end]
// of the text read, or unq[start:end] of the names that needed decoding, and
// the sum of those bytes.
type nameSpan struct {
	sum        uint64
	start, end int32
	unquoted   bool
}

// openObject is an object open in namesRepeatLarge's walk: where its names
// start among the names kept and among the decoded bytes.
type openObject struct {
	names, unq int32
}

// namesRepeatLarge answers what jsontext answers when it refuses a name an
// object holds twice: true for text that is not JSON, and for an object that
// names a member twice, its names compared as decoded, invalid UTF-8 and a
// lone surrogate as U+FFFD. Each object's names are sorted when it closes.
func namesRepeatLarge(data []byte) bool {
	if len(data) > math.MaxInt32 {
		return !jsontext.Value(data).IsValid(repeatOptions)
	}
	if !jsontext.Value(data).IsValid(validOptions) {
		return true
	}
	var nameBuf [maxLargeNames]nameSpan
	var openBuf [maxLargeObjects]openObject
	var unqBuf [maxLargeUnquoted]byte
	names, opens, unq := nameBuf[:0], openBuf[:0], unqBuf[:0]
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '{':
			opens = append(opens, openObject{names: int32(len(names)), unq: int32(len(unq))})
		case '}':
			open := opens[len(opens)-1]
			opens = opens[:len(opens)-1]
			if sortedNamesRepeat(names[open.names:], data, unq) {
				return true
			}
			names, unq = names[:open.names], unq[:open.unq]
		case '"':
			start := i + 1
			end, escaped, ascii := stringEnd(data, start)
			i = end
			if len(opens) == 0 || !followedByColon(data, end+1) {
				continue
			}
			if !escaped && (ascii || utf8.Valid(data[start:end])) {
				names = append(names, nameSpan{sum: maphash.Bytes(holdSeed, data[start:end]), start: int32(start), end: int32(end)})
				continue
			}
			// The text is JSON: its only error is invalid UTF-8, which comes
			// back as U+FFFD, as jsontext compares it.
			from := len(unq)
			unq, _ = jsontext.AppendUnquote(unq, data[start-1:end+1])
			names = append(names, nameSpan{sum: maphash.Bytes(holdSeed, unq[from:]), start: int32(from), end: int32(len(unq)), unquoted: true})
		}
	}
	return false
}

// sortedNamesRepeat reports whether two of names, one object's, are the same:
// sorted by their sums, the names of one sum are compared with each other.
func sortedNamesRepeat(names []nameSpan, data, unq []byte) bool {
	if len(names) < 2 {
		return false
	}
	text := func(n nameSpan) []byte {
		if n.unquoted {
			return unq[n.start:n.end]
		}
		return data[n.start:n.end]
	}
	slices.SortFunc(names, func(a, b nameSpan) int { return cmp.Compare(a.sum, b.sum) })
	for i := 1; i < len(names); i++ {
		for j := i - 1; j >= 0 && names[j].sum == names[i].sum; j-- {
			if bytes.Equal(text(names[j]), text(names[i])) {
				return true
			}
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
