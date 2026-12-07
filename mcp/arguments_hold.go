package mcp

import (
	"hash/maphash"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// maxEscapedName is the longest decoded name, in bytes, an object member whose
// name holds an escape can have and still be found: a longer one answers
// false, so the map is bound.
const maxEscapedName = 256

// holdSeed seeds the hashes argumentsHold sums an object's names with. It is
// made when the process starts, so no client can choose names whose sums
// agree.
var holdSeed = maphash.MakeSeed()

// argumentsHold reports whether v, a call's arguments as the getters read
// them, still holds what sent, the JSON text its decode read, decodes to:
// whether reflect.DeepEqual would find v equal to what json.Unmarshal into an
// any builds of sent. It walks sent alongside v and allocates nothing. Any
// doubt answers false, since a v taken for unchanged when it changed is the
// one wrong answer that matters: an escape it cannot settle, invalid UTF-8, a
// value of a type the decode does not build. The walk is driven by sent, so a
// cyclic v cannot make it loop.
func argumentsHold(sent []byte, v any) bool {
	h := holdWalk{data: sent}
	return h.holds(v)
}

// holdWalk is argumentsHold's position in sent.
type holdWalk struct {
	data []byte
	pos  int
	// unescaped counts the characters read out of strings with an escape,
	// the walk's only work beyond its pass over data: no more than data has
	// bytes, however many names an object holds.
	unescaped int
	// doubt is set when the walk answered false for a string it could not
	// read, not for a difference it found: a name with an escape that it
	// cannot decode or that is longer than maxEscapedName, or invalid UTF-8
	// in a name or a value. An object that names a member twice also reads
	// as changed, with no doubt noted; namesRepeat tells those.
	doubt bool
}

// holds is argumentsHold on the walk's data, from its start.
func (h *holdWalk) holds(v any) bool {
	if !h.value(v) {
		return false
	}
	h.space()
	return h.pos == len(h.data)
}

func (h *holdWalk) space() {
	for h.pos < len(h.data) {
		switch h.data[h.pos] {
		case ' ', '\t', '\n', '\r':
			h.pos++
		default:
			return
		}
	}
}

// value reports whether the JSON value at h.pos decodes to v, and moves past
// it.
func (h *holdWalk) value(v any) bool {
	h.space()
	if h.pos >= len(h.data) {
		return false
	}
	switch c := h.data[h.pos]; c {
	case '{':
		m, ok := v.(map[string]any)
		return ok && m != nil && h.object(m)
	case '[':
		a, ok := v.([]any)
		return ok && a != nil && h.array(a)
	case '"':
		s, ok := v.(string)
		if !ok {
			return false
		}
		token, escaped, ok := h.str()
		return ok && h.stringHolds(token, escaped, s)
	case 't':
		b, ok := v.(bool)
		return ok && b && h.literal("true")
	case 'f':
		b, ok := v.(bool)
		return ok && !b && h.literal("false")
	case 'n':
		return v == nil && h.literal("null")
	default:
		f, ok := v.(float64)
		return ok && h.number(f)
	}
}

func (h *holdWalk) literal(word string) bool {
	if len(h.data)-h.pos < len(word) || string(h.data[h.pos:h.pos+len(word)]) != word {
		return false
	}
	h.pos += len(word)
	return true
}

// object reports whether the object at h.pos decodes to m. Its members must
// match m's entries one for one: each name is found in m with a value that
// holds, and the names' hashes sum to those of m's names, which tells a
// duplicated name, whose last value the decode keeps, from an entry sent once.
// The member count the sum implies is checked first, to answer a count that
// differs without hashing m's names. A name with an escape is decoded once
// once and looked up as any other.
func (h *holdWalk) object(m map[string]any) bool {
	h.pos++
	members := 0
	var sum uint64
	h.space()
	if h.pos < len(h.data) && h.data[h.pos] == '}' {
		h.pos++
		return len(m) == 0
	}
	for {
		h.space()
		if h.pos >= len(h.data) || h.data[h.pos] != '"' {
			return false
		}
		token, escaped, ok := h.str()
		if !ok {
			return false
		}
		var value any
		var found bool
		if !escaped {
			if !utf8.Valid(token) {
				h.doubt = true
				return false
			}
			value, found = m[string(token)]
			sum += maphash.Bytes(holdSeed, token)
		} else {
			var hash uint64
			value, found, hash = h.lookupEscaped(m, token)
			sum += hash
		}
		if !found {
			return false
		}
		h.space()
		if h.pos >= len(h.data) || h.data[h.pos] != ':' {
			return false
		}
		h.pos++
		if !h.value(value) {
			return false
		}
		members++
		h.space()
		if h.pos >= len(h.data) {
			return false
		}
		switch h.data[h.pos] {
		case ',':
			h.pos++
		case '}':
			h.pos++
			if members != len(m) {
				return false
			}
			for name := range m {
				sum -= maphash.String(holdSeed, name)
			}
			return sum == 0
		default:
			return false
		}
	}
}

// array reports whether the array at h.pos decodes to a.
func (h *holdWalk) array(a []any) bool {
	h.pos++
	h.space()
	if h.pos < len(h.data) && h.data[h.pos] == ']' {
		h.pos++
		return len(a) == 0
	}
	for i := 0; ; i++ {
		if i >= len(a) || !h.value(a[i]) {
			return false
		}
		h.space()
		if h.pos >= len(h.data) {
			return false
		}
		switch h.data[h.pos] {
		case ',':
			h.pos++
		case ']':
			h.pos++
			return i+1 == len(a)
		default:
			return false
		}
	}
}

// str moves past the string at h.pos and returns its text between the
// quotes and whether it holds an escape.
func (h *holdWalk) str() (token []byte, escaped, ok bool) {
	start := h.pos + 1
	for i := start; i < len(h.data); i++ {
		switch h.data[i] {
		case '"':
			h.pos = i + 1
			return h.data[start:i], escaped, true
		case '\\':
			escaped = true
			i++
		}
	}
	return nil, false, false
}

// number reports whether the number at h.pos reads as f, as json.Unmarshal
// reads it: the float64 nearest its literal.
func (h *holdWalk) number(f float64) bool {
	start := h.pos
	for h.pos < len(h.data) {
		c := h.data[h.pos]
		if '0' <= c && c <= '9' || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E' {
			h.pos++
			continue
		}
		break
	}
	literal := h.data[start:h.pos]
	if n, ok := smallInteger(literal); ok {
		return float64(n) == f
	}
	parsed, err := strconv.ParseFloat(string(literal), 64)
	return err == nil && parsed == f
}

// smallInteger reads literal as an integer of at most 15 digits, which a
// float64 holds exactly.
func smallInteger(literal []byte) (int64, bool) {
	digits := literal
	if len(digits) > 0 && digits[0] == '-' {
		digits = digits[1:]
	}
	if len(digits) == 0 || len(digits) > 15 {
		return 0, false
	}
	var n int64
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	if len(literal) != len(digits) {
		n = -n
	}
	return n, true
}

// stringHolds reports whether token, a JSON string's text between its quotes,
// decodes to s. Without an escape it must be valid UTF-8 and equal s; with
// one, it is decoded as encoding/json does and compared as it goes.
func (h *holdWalk) stringHolds(token []byte, escaped bool, s string) bool {
	if !escaped {
		if !utf8.Valid(token) {
			h.doubt = true
			return false
		}
		return string(token) == s
	}
	var char [utf8.UTFMax]byte
	j := 0
	for i := 0; i < len(token); {
		n, next, ok := unescapeNext(token, i, &char)
		h.unescaped++
		if !ok {
			h.doubt = true
			return false
		}
		if len(s)-j < n || string(char[:n]) != s[j:j+n] {
			return false
		}
		i, j = next, j+n
	}
	return j == len(s)
}

// lookupEscaped finds the entry of m that token, the text of a name with an
// escape, names, decoding it once into a buffer on its own stack frame, and
// returns its value and the name's hash. A name it cannot decode or longer
// than maxEscapedName is not found.
func (h *holdWalk) lookupEscaped(m map[string]any, token []byte) (value any, found bool, hash uint64) {
	var name [maxEscapedName]byte
	n, ok := h.unescapeName(token, name[:])
	if !ok {
		h.doubt = true
		return nil, false, 0
	}
	value, found = m[string(name[:n])]
	return value, found, maphash.Bytes(holdSeed, name[:n])
}

// unescapeName decodes token, the text of a name with an escape, into buf
// and returns its length; ok is false when it cannot be read or does not fit.
func (h *holdWalk) unescapeName(token, buf []byte) (int, bool) {
	var char [utf8.UTFMax]byte
	n := 0
	for i := 0; i < len(token); {
		size, next, ok := unescapeNext(token, i, &char)
		h.unescaped++
		if !ok || len(buf)-n < size {
			return 0, false
		}
		n += copy(buf[n:], char[:size])
		i = next
	}
	return n, true
}

// unescapeNext decodes the character at token[i], in a JSON string's text
// between its quotes, as encoding/json does: an escape as its character, a
// surrogate pair as one, a lone surrogate as U+FFFD. It writes the
// character's UTF-8 bytes to char and returns how many and the index past
// it; ok is false for invalid UTF-8 or an escape it cannot read.
func unescapeNext(token []byte, i int, char *[utf8.UTFMax]byte) (n, next int, ok bool) {
	if token[i] != '\\' {
		r, size := utf8.DecodeRune(token[i:])
		if r == utf8.RuneError && size == 1 {
			return 0, 0, false
		}
		return copy(char[:], token[i:i+size]), i + size, true
	}
	if i+1 >= len(token) {
		return 0, 0, false
	}
	var r rune
	switch token[i+1] {
	case '"', '\\', '/':
		r = rune(token[i+1])
	case 'b':
		r = '\b'
	case 'f':
		r = '\f'
	case 'n':
		r = '\n'
	case 'r':
		r = '\r'
	case 't':
		r = '\t'
	case 'u':
		first, ok := hex4(token[i+2:])
		if !ok {
			return 0, 0, false
		}
		r = first
		i += 4
		if utf16.IsSurrogate(r) {
			r = utf8.RuneError
			if i+7 < len(token) && token[i+2] == '\\' && token[i+3] == 'u' {
				if second, ok := hex4(token[i+4:]); ok {
					if pair := utf16.DecodeRune(first, second); pair != utf8.RuneError {
						r = pair
						i += 6
					}
				}
			}
		}
	default:
		return 0, 0, false
	}
	return utf8.EncodeRune(char[:], r), i + 2, true
}

// hex4 reads the four hex digits a \u escape starts b with.
func hex4(b []byte) (rune, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var r rune
	for _, c := range b[:4] {
		switch {
		case '0' <= c && c <= '9':
			c -= '0'
		case 'a' <= c && c <= 'f':
			c = c - 'a' + 10
		case 'A' <= c && c <= 'F':
			c = c - 'A' + 10
		default:
			return 0, false
		}
		r = r<<4 | rune(c)
	}
	return r, true
}
