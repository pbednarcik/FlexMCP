// Package weburl holds the one check of the url a URL-mode elicitation may
// carry, which the mcp and client packages share.
package weburl

import "net/url"

// IsWebAddress reports whether raw is an http or https URL with a host and no
// userinfo, the only url a URL-mode elicitation may carry: the user is shown
// its host and sent there in a browser (ClientFeatures.md rows 7, 13-14). Any
// other scheme, such as javascript:, file: or an application's own, would
// reach the opener as the server wrote it; userinfo puts a name before the
// host the browser goes to, as https://trusted.example@evil.example/ does,
// and a server puts no credentials in the url (row 15). url.Parse lowers the
// scheme.
func IsWebAddress(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil
}
