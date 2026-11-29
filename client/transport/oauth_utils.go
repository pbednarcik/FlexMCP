package transport

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// GenerateRandomString generates a random string of the specified length,
// which is positive.
func GenerateRandomString(length int) (string, error) {
	if length <= 0 {
		return "", errors.New("random string length must be positive")
	}
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(bytes)[:length], nil
}

// GenerateCodeVerifier generates a code verifier for PKCE
func GenerateCodeVerifier() (string, error) {
	// According to RFC 7636, the code verifier should be between 43 and 128 characters
	return GenerateRandomString(64)
}

// GenerateCodeChallenge generates a code challenge from a code verifier
func GenerateCodeChallenge(codeVerifier string) string {
	// SHA256 hash the code verifier
	hash := sha256.Sum256([]byte(codeVerifier))
	// Base64url encode the hash
	return base64.RawURLEncoding.EncodeToString(hash[:])
}

// GenerateState generates a state parameter for OAuth
func GenerateState() (string, error) {
	return GenerateRandomString(32)
}

// ValidateRedirectURI validates that a redirect URI is secure: an HTTPS URL,
// or an HTTP URL on a loopback host (RFC 8252 section 7.3), in either case
// with a host, without credentials and without a fragment (RFC 6749 section
// 3.1.2). This helper is advisory: the OAuth handler does not call it.
func ValidateRedirectURI(redirectURI string) error {
	if redirectURI == "" {
		return errors.New("redirect URI cannot be empty")
	}

	parsedURL, err := url.Parse(redirectURI)
	if err != nil {
		return fmt.Errorf("invalid redirect URI: %w", err)
	}
	hostname := parsedURL.Hostname()
	if hostname == "" {
		return errors.New("redirect URI must have a host")
	}
	if parsedURL.User != nil {
		return errors.New("redirect URI must not carry credentials")
	}
	if parsedURL.Fragment != "" || strings.HasSuffix(redirectURI, "#") {
		return errors.New("redirect URI must not have a fragment")
	}

	switch parsedURL.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(hostname) {
			return nil
		}
		return errors.New("HTTP redirect URI must use a loopback host")
	}
	return errors.New("redirect URI must use either HTTP on a loopback host or HTTPS")
}

// isLoopbackHost reports whether hostname, a URL's host without its port,
// is localhost or a loopback address: the one place OAuth 2.1 section 1.5
// lets http stand in for https. It takes localhost in any case, for a
// redirect URI, which the user's browser opens and lowers the host of; a
// request this package sends goes by tokenMayTravelTo.
func isLoopbackHost(hostname string) bool {
	if equalFoldASCII(hostname, "localhost") {
		return true
	}
	ip := net.ParseIP(hostname)
	return ip != nil && ip.IsLoopback()
}

// tokenMayTravelTo reports whether an access token may be sent to rawURL:
// over https, or over http to a host a request reaches without leaving the
// machine. That is the host Go's proxy rule never proxies
// (http.ProxyFromEnvironment): a loopback IP literal, or the name localhost
// in lower case and with no final dot. LOCALHOST names the same host, but a
// request to it goes to any http proxy the environment names, which would
// read the token in clear.
func tokenMayTravelTo(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	// url.Parse lowers the scheme.
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// tokenProxiedInClear reports whether req, over plain http, goes through a
// proxy client's transport names, which would read a token in clear whatever
// tokenMayTravelTo says. Only an *http.Transport's Proxy is asked, the
// default one's included (ErrInsecureResource); a Proxy that fails fails the
// request, which then sends nothing.
func tokenProxiedInClear(client *http.Client, req *http.Request) bool {
	if req.URL.Scheme != "http" {
		return false
	}
	roundTripper := client.Transport
	if roundTripper == nil {
		roundTripper = http.DefaultTransport
	}
	transport, ok := roundTripper.(*http.Transport)
	if !ok || transport.Proxy == nil {
		return false
	}
	proxy, err := transport.Proxy(req)
	return err == nil && proxy != nil
}

// errTokenProxied refuses a token to a request tokenProxiedInClear proxies.
func errTokenProxied(req *http.Request) error {
	return fmt.Errorf("%w: %s goes through an http proxy", ErrInsecureResource, req.URL.Redacted())
}

// redactedURL is rawURL with its password, if any, masked, for an error to
// print.
func redactedURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "(an unparsable URL)"
	}
	return u.Redacted()
}
