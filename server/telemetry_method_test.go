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

// The cut lands on a rune's start, so what a span or a line keeps of a
// client's text is still valid UTF-8.
func TestBoundedText_CutsAtARuneStart(t *testing.T) {
	fits := strings.Repeat("é", maxTelemetryText/2)
	assert.Equal(t, fits, boundedText(fits))

	// One byte, then two-byte runes: the bound falls inside a rune.
	long := "x" + strings.Repeat("é", maxTelemetryText)
	got := boundedText(long)
	assert.True(t, utf8.ValidString(got), "a cut inside a rune: %q", got[len(got)-2:])
	assert.Len(t, got, maxTelemetryText-1)
	assert.True(t, strings.HasPrefix(long, got))
}
