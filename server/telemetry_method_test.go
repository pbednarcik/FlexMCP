package server

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every method dispatchRequest has a case for keeps its own name in spans and
// log lines, a gate refusing it or not: a generator that dropped one from
// dispatchedMethod would file it under _OTHER.
func TestTelemetryMethod_KeepsEveryDispatchedMethod(t *testing.T) {
	require.NotEmpty(t, dispatchGates)
	for _, gate := range dispatchGates {
		assert.Equal(t, string(gate.method), telemetryMethod(string(gate.method)))
	}
	for _, method := range []string{"", "tools/calls", "Tools/call", "notifications/initialized"} {
		assert.Equalf(t, otherMethod, telemetryMethod(method), "method %q", method)
	}
}

// The bound the docs promise: a span or a line keeps the first 256 bytes of
// a longer client text.
func TestBoundedText_KeepsTheFirst256Bytes(t *testing.T) {
	long := strings.Repeat("a", 1<<10)
	got := boundedText(long)
	assert.Equal(t, 256, len(got))
	assert.True(t, strings.HasPrefix(long, got))
}

// The cut lands on a rune's start, so what a span or a line keeps of a
// client's text is still valid UTF-8: the longest prefix of whole runes that
// fits, whichever byte of a two-, three- or four-byte rune the bound falls on.
func TestBoundedText_CutsAtARuneStart(t *testing.T) {
	fits := strings.Repeat("é", maxTelemetryText/2)
	assert.Equal(t, fits, boundedText(fits))

	for _, r := range []string{"é", "€", "😀"} {
		for pad := range len(r) {
			long := strings.Repeat("x", pad) + strings.Repeat(r, maxTelemetryText)
			want := pad + (maxTelemetryText-pad)/len(r)*len(r)
			got := boundedText(long)
			assert.Truef(t, strings.HasPrefix(long, got), "%d-byte runes after %d bytes: not a prefix", len(r), pad)
			assert.Equalf(t, want, len(got), "%d-byte runes after %d bytes", len(r), pad)
			assert.Truef(t, utf8.ValidString(got), "%d-byte runes after %d bytes: a cut inside a rune", len(r), pad)
		}
	}
}
