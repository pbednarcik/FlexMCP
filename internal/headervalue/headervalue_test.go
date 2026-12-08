package headervalue

import (
	"encoding/json"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestIsPlain(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", true},
		{"us-east-1", true},
		{"us west\t1", true},
		{" ~!\"#", true},
		{"=?base64?Y2Fmw6k=?=", true},
		{"café", false},
		{"東京", false},
		{"a\x7fb", false},
		{"a\x00b", false},
		{"a\x1fb", false},
		{"a\rb", false},
		{"a\nb", false},
		{"\xff", false},
	} {
		if got := IsPlain(tc.value); got != tc.want {
			t.Errorf("IsPlain(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

// jsonNumberSpellings are header values an integer Mcp-Param-* header may
// arrive as: the JSON number spellings, and those strconv.ParseFloat reads
// beside them (a sign, leading zeros, Go's hex floats and digit separators,
// Inf and NaN).
var jsonNumberSpellings = []struct {
	value string
	want  bool
}{
	{"0", true},
	{"-0", true},
	{"16", true},
	{"-16", true},
	{"16.0", true},
	{"-0.0", true},
	{"0.5", true},
	{"1.6e1", true},
	{"1.6E1", true},
	{"160e-1", true},
	{"1e+2", true},
	{"0e0", true},
	{"9007199254740993", true},
	{"1e400", true},
	{"", false},
	{"-", false},
	{"+16", false},
	{"016", false},
	{"00", false},
	{"-016", false},
	{"0x10", false},
	{"0x10p0", false},
	{"0X10P0", false},
	{"0x1_0p0", false},
	{"0x8p1", false},
	{"0b10000", false},
	{"0o20", false},
	{"1_6", false},
	{"16.", false},
	{".16e2", false},
	{"1.e1", false},
	{"1e", false},
	{"1e+", false},
	{"1.6e1x", false},
	{"Inf", false},
	{"+Inf", false},
	{"infinity", false},
	{"NaN", false},
	{" 16", false},
	{"16 ", false},
	{"16\t", false},
	{"1,6", false},
	{"١٦", false},
	{`"16"`, false},
}

// isJSONNumberText is the reference: json.Valid reads s as one value, and
// only a number starts with a minus or a digit and ends with a digit, which
// leaves no room for the whitespace json.Valid allows around a value.
func isJSONNumberText(s string) bool {
	if s == "" {
		return false
	}
	first, last := s[0], s[len(s)-1]
	return (first == '-' || '0' <= first && first <= '9') && '0' <= last && last <= '9' && json.Valid([]byte(s))
}

func TestIsJSONNumber(t *testing.T) {
	for _, tc := range jsonNumberSpellings {
		if got := IsJSONNumber(tc.value); got != tc.want {
			t.Errorf("IsJSONNumber(%q) = %v, want %v", tc.value, got, tc.want)
		}
		if ref := isJSONNumberText(tc.value); ref != tc.want {
			t.Errorf("the table says %q is a JSON number: %v, json.Valid: %v", tc.value, tc.want, ref)
		}
	}
}

func FuzzIsJSONNumber(f *testing.F) {
	for _, tc := range jsonNumberSpellings {
		f.Add(tc.value)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if got, want := IsJSONNumber(s), isJSONNumberText(s); got != want {
			t.Errorf("IsJSONNumber(%q) = %v, json.Valid reads a number: %v", s, got, want)
		}
	})
}

// integerSpellings are header values beside the safe integer each is checked
// against: those that are exactly it, and those that only round to it as a
// float64, are past the safe range, or are no JSON number at all.
var integerSpellings = []struct {
	value string
	n     int64
	want  bool
}{
	{"16", 16, true},
	{"16.0", 16, true},
	{"1.6e1", 16, true},
	{"1.6E+1", 16, true},
	{"160e-1", 16, true},
	{"0.16e2", 16, true},
	{"-16", -16, true},
	{"-1.6e1", -16, true},
	{"0", 0, true},
	{"-0", 0, true},
	{"-0.0", 0, true},
	{"0.0000e5", 0, true},
	// A zero with a huge exponent is read under a deadline instead (see
	// TestEqualsIntegerReadsAZeroWithAHugeExponentAtOnce).
	{"-0.000e-99999999999999999", 0, true},
	{"9007199254740991", 9007199254740991, true},
	{"-9007199254740991", -9007199254740991, true},
	{"9.007199254740991e15", 9007199254740991, true},
	{"90071992547409910e-1", 9007199254740991, true},
	{"1e15", 1000000000000000, true},
	{"10e-1", 1, true},
	{"1" + strings.Repeat("0", 400) + "e-400", 1, true},
	{"1" + strings.Repeat("0", 400) + "e-399", 10, true},
	{"16.000000000000001", 16, false},
	{"15.9999999999999999", 16, false},
	{"1.6000000000000001e1", 16, false},
	{"1e-400", 0, false},
	{"-1e-400", 0, false},
	{"0." + strings.Repeat("0", 400) + "1", 0, false},
	{"9007199254740990.6", 9007199254740991, false},
	{"1" + strings.Repeat("0", 400) + "e-398", 10, false},
	{"9007199254740992", 9007199254740991, false},
	{"9007199254740993", 9007199254740991, false},
	{"9.007199254740992e15", 9007199254740991, false},
	{"1e400", 0, false},
	{"1e999999999999999999999", 1, false},
	{"0.01e1", 0, false},
	{"1.5", 1, false},
	{"1.5", 2, false},
	{"-16", 16, false},
	{"16", -16, false},
	{"+16", 16, false},
	{"016", 16, false},
	{"16.", 16, false},
	{"0x10", 16, false},
	{"", 0, false},
	// Zero is no other integer.
	{"0", 16, false},
	{"-0", 1, false},
	{"0.0e5", -7, false},
	// A mantissa past 2^64 wraps a uint64 onto a small value.
	{"18446744073709551632", 16, false},
	{"18446744073709551616", 0, false},
	// An exponent of 2^64, or 2^64-1, wraps an int64 onto 0, or -1.
	{"16e18446744073709551616", 16, false},
	{"160e18446744073709551615", 16, false},
}

func TestEqualsInteger(t *testing.T) {
	for _, tc := range integerSpellings {
		if got := EqualsInteger(tc.value, tc.n); got != tc.want {
			t.Errorf("EqualsInteger(%.40q, %d) = %v, want %v", tc.value, tc.n, got, tc.want)
		}
		if ref, ok := exactlyInteger(tc.value, tc.n); !ok || ref != tc.want {
			t.Errorf("the table says %.40q is %d: %v, math/big: %v (decided %v)", tc.value, tc.n, tc.want, ref, ok)
		}
	}
}

// A zero with a huge exponent is read as fast as a short one: the value is
// not scaled by its exponent, which can take up to 2^40 steps. The calls run
// apart so that a stuck one fails here by name, within a deadline no loaded
// machine comes near, and not at the test binary's timeout.
func TestEqualsIntegerReadsAZeroWithAHugeExponentAtOnce(t *testing.T) {
	done := make(chan bool, 1)
	go func() {
		done <- EqualsInteger("0e"+strings.Repeat("9", 20), 0) && EqualsInteger("0.0e1099511627776", 0)
	}()
	select {
	case equal := <-done:
		if !equal {
			t.Errorf("a zero with a huge exponent is not 0")
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("EqualsInteger of a zero with a huge exponent did not return within 30s")
	}
}

// EqualsInteger reads the header in place, however long it is.
func TestEqualsIntegerAllocatesNothing(t *testing.T) {
	long := "1" + strings.Repeat("0", 1<<20) + "e-1048576"
	for _, s := range []string{"16", "1.6e1", "16.000000000000001", "1e-400", long} {
		if allocs := testing.AllocsPerRun(100, func() { _ = EqualsInteger(s, 1) }); allocs != 0 {
			t.Errorf("EqualsInteger(%.20q) allocates %v times", s, allocs)
		}
	}
	if !EqualsInteger(long, 1) {
		t.Errorf("a 1 MiB spelling of 1 is not 1")
	}
}

// exactlyInteger is the reference: whether s, a JSON number, is exactly n,
// by math/big. An exponent past a thousand is decided without it for a
// spelling under 900 bytes (its value is zero, or no safe integer); ok is
// false for a longer one.
func exactlyInteger(s string, n int64) (equal, ok bool) {
	if !isJSONNumberText(s) {
		return false, true
	}
	mantissa, exponent := s, int64(0)
	if at := strings.IndexAny(s, "eE"); at >= 0 {
		mantissa = s[:at]
		e, err := strconv.ParseInt(strings.TrimPrefix(s[at+1:], "+"), 10, 64)
		if err != nil || e > 1000 || e < -1000 {
			if len(s) > 900 {
				return false, false
			}
			return strings.Trim(mantissa, "-0.") == "" && n == 0, true
		}
		exponent = e
	}
	r, ok := new(big.Rat).SetString(mantissa)
	if !ok {
		return false, false
	}
	scale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(max(exponent, -exponent)), nil))
	if exponent < 0 {
		r.Quo(r, scale)
	} else {
		r.Mul(r, scale)
	}
	return r.Cmp(new(big.Rat).SetInt64(n)) == 0, true
}

// FuzzEqualsInteger compares EqualsInteger with math/big on any header and
// safe integer, and on any header beside the integer it spells, when it
// spells one.
func FuzzEqualsInteger(f *testing.F) {
	for _, tc := range integerSpellings {
		f.Add(tc.value, tc.n)
	}
	f.Fuzz(func(t *testing.T, s string, n int64) {
		const safe = 1<<53 - 1
		n %= safe + 1
		if n&1 == 1 && len(s) < 900 && isJSONNumberText(s) {
			if v, err := strconv.ParseFloat(s, 64); err == nil && -safe <= v && v <= safe {
				n = int64(v)
			}
		}
		want, ok := exactlyInteger(s, n)
		if !ok {
			t.Skip("past what the reference decides cheaply")
		}
		if got := EqualsInteger(s, n); got != want {
			t.Errorf("EqualsInteger(%q, %d) = %v, math/big: %v", s, n, got, want)
		}
	})
}
