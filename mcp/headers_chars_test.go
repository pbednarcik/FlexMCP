package mcp

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A value of Mcp-Name or an Mcp-Param-* header is plain header-safe ASCII or
// Base64-wrapped (Transports.md row 32). One with other characters is
// refused, even when it equals the body's (row 34): a proxy may read its
// bytes as another value, and route or authorize on that one.
func TestHeaderValuesWithInvalidCharactersAreRefused(t *testing.T) {
	cases := []struct {
		name    string
		header  string
		body    string
		refused bool
	}{
		{"raw non-ASCII", "café", "café", true},
		{"raw CJK", "東京", "東京", true},
		{"a raw DEL", "a\x7fb", "a\x7fb", true},
		{"a raw control character", "a\x01b", "a\x01b", true},
		{"Base64-wrapped non-ASCII", "=?base64?Y2Fmw6k=?=", "café", false},
		{"visible ASCII, space and tab", "us west\t1", "us west\t1", false},
	}
	bindings := ExtractParamHeaderBindings(headerTool())
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			params, err := json.Marshal(map[string]any{"name": "query", "arguments": map[string]any{"region": tc.body}})
			require.NoError(t, err)
			paramErr := ValidateParamHeadersWithBindings(func(name string) (string, bool) {
				if name == HeaderParamPrefix+"Region" {
					return tc.header, true
				}
				return "", false
			}, bindings, params)

			nameErr := ValidateStandardHeadersWithName(func(name string) string {
				switch name {
				case HeaderMethod:
					return string(MethodPromptsGet)
				case HeaderName:
					return tc.header
				}
				return ""
			}, ProtocolVersion20260728, MethodPromptsGet, func() (string, bool) { return tc.body, true })

			for header, err := range map[string]error{HeaderParamPrefix + "Region": paramErr, HeaderName: nameErr} {
				if !tc.refused {
					assert.NoError(t, err, header)
					continue
				}
				var mismatch HeaderMismatchError
				require.True(t, errors.As(err, &mismatch), "%s: %v", header, err)
				assert.Equal(t, HeaderMismatchError{Header: header, Reason: "invalid characters"}, mismatch)
			}
		})
	}
}
