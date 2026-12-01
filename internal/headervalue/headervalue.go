// Package headervalue holds the one check of an Mcp-Name or Mcp-Param-*
// value as it arrives, which the mcp and server packages share.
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
