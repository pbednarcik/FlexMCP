// Package headervalue holds the checks of an Mcp-Name or Mcp-Param-* value
// as it arrives, which the mcp and server packages share.
package headervalue

// IsPlain reports whether v holds only what a header value may carry
// unencoded: visible ASCII, space and horizontal tab (RFC 9110, section 5.5).
// A value with any other byte travels Base64-wrapped (Transports.md row 32),
// and one that arrives raw is refused (row 34): a proxy may read its bytes as
// another value. A Base64-wrapped value is plain itself.
func IsPlain(v string) bool {
	for i := 0; i < len(v); i++ {
		if c := v[i]; c != '\t' && (c < 0x20 || c > 0x7e) {
			return false
		}
	}
	return true
}

// IsJSONNumber reports whether s is a number as JSON spells one (RFC 8259,
// section 6): an optional minus, an integer part without a leading zero, an
// optional fraction and an optional exponent. An integer Mcp-Param-* value
// compares numerically only so spelled (Transports.md row 34):
// strconv.ParseFloat also reads a plus sign, leading zeros, Go's hex floats,
// digit separators, Inf and NaN, where a gateway reading the header as a JSON
// number reads another value or none.
func IsJSONNumber(s string) bool {
	i := 0
	if i < len(s) && s[i] == '-' {
		i++
	}
	switch {
	case i < len(s) && s[i] == '0':
		i++
	case i < len(s) && '1' <= s[i] && s[i] <= '9':
		i = skipDigits(s, i+1)
	default:
		return false
	}
	if i < len(s) && s[i] == '.' {
		j := skipDigits(s, i+1)
		if j == i+1 {
			return false
		}
		i = j
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		j := skipDigits(s, i)
		if j == i {
			return false
		}
		i = j
	}
	return i == len(s)
}

// maxSafeInteger is the largest magnitude of an integer Mcp-Param-* value:
// a safe integer, one a float64 holds exactly.
const maxSafeInteger = 1<<53 - 1

// maxExponent bounds the exponent EqualsInteger reads. Past it a number with
// a nonzero digit is no safe integer whichever way the exponent points, and
// one without is zero.
const maxExponent = 1 << 40

// EqualsInteger reports whether s is a JSON number (see IsJSONNumber) whose
// exact value is n, a safe integer. An integer Mcp-Param-* value compares
// numerically (Transports.md row 34), and exactly: 16.0, 1.6e1 and 160e-1
// are 16 and -0 is 0, but 16.000000000000001 and 1e-400 are not 16 and 0,
// although a float64 rounds them so, since a gateway reading the header as an
// exact JSON number reads another value. It reads s in place.
func EqualsInteger(s string, n int64) bool {
	if !IsJSONNumber(s) {
		return false
	}
	negative := s[0] == '-'
	start := 0
	if negative {
		start = 1
	}
	// The mantissa is s[start:end], its point at point (end when it has
	// none), and its exponent, saturated at maxExponent, follows end.
	end, point := start, -1
	for ; end < len(s) && s[end] != 'e' && s[end] != 'E'; end++ {
		if s[end] == '.' {
			point = end
		}
	}
	if point < 0 {
		point = end
	}
	exponent := int64(0)
	if end < len(s) {
		i, below := end+1, false
		if s[i] == '+' || s[i] == '-' {
			below = s[i] == '-'
			i++
		}
		for ; i < len(s) && exponent < maxExponent; i++ {
			exponent = exponent*10 + int64(s[i]-'0')
		}
		exponent = min(exponent, maxExponent)
		if below {
			exponent = -exponent
		}
	}
	// A digit at k stands for 10 to the power of its place: point-1-k before
	// the point, point-k after it, plus the exponent. One below 10^0 must be
	// zero; the rest, read from the highest, make the value, which must stay
	// safe.
	var value uint64
	lowest := int64(0)
	for k := start; k < end; k++ {
		if k == point {
			continue
		}
		place := int64(point-1-k) + exponent
		if k > point {
			place++
		}
		digit := uint64(s[k] - '0')
		if place < 0 {
			if digit != 0 {
				return false
			}
			continue
		}
		if value = value*10 + digit; value > maxSafeInteger {
			return false
		}
		lowest = place
	}
	for ; value != 0 && lowest > 0; lowest-- {
		if value *= 10; value > maxSafeInteger {
			return false
		}
	}
	switch {
	case value == 0:
		return n == 0
	case negative:
		return n < 0 && uint64(-n) == value
	default:
		return n > 0 && uint64(n) == value
	}
}

// skipDigits returns the index of the first byte of s at or after i that is
// not an ASCII digit.
func skipDigits(s string, i int) int {
	for i < len(s) && '0' <= s[i] && s[i] <= '9' {
		i++
	}
	return i
}
