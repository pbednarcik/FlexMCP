package client

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

// The cut lands on a rune's start, so what a span keeps of a server's text
// is still valid UTF-8.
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
