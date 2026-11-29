package transport

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// meshBase is an MCP URL as a service mesh has one: plain http to a host
// that is not loopback, reached through a sidecar that adds mTLS.
const meshBase = "http://svc.ns:8080/mcp"

// AllowPlainHTTP sends the token over plain http to a host that is not
// loopback, for a hop a sidecar or proxy protects; without it the same send
// is refused with ErrInsecureResource. The host is dialled to a test
// listener, so a token that went out would be seen.
func TestAllowPlainHTTPSendsTheTokenToAMeshSidecar(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		for _, allow := range []bool{true, false} {
			name := kind + " without AllowPlainHTTP"
			if allow {
				name = kind + " with AllowPlainHTTP"
			}
			t.Run(name, func(t *testing.T) {
				got, client := authorizationRecorder(t)
				cfg := storedToken(t, meshBase)
				cfg.AllowPlainHTTP = allow

				err := sendWithOAuth(t, kind, meshBase, client, cfg)

				var header string
				select {
				case header = <-got:
				default:
				}
				if allow {
					if header != "Bearer at-secret" {
						t.Fatalf("the sidecar received Authorization=%q (error %v); want %q", header, err, "Bearer at-secret")
					}
					return
				}
				if header != "" {
					t.Fatalf("the server received Authorization=%q over plain http (error %v); want the token kept back", header, err)
				}
				if !errors.Is(err, ErrInsecureResource) {
					t.Fatalf("the send ended with %v; want ErrInsecureResource", err)
				}
			})
		}
	}
}

// AllowPlainHTTP vouches for the hop to the host the application named, not
// for a proxy the caller's transport names, which reads the token in clear:
// that refusal stays.
func TestAllowPlainHTTPStillKeepsTheTokenFromAProxy(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		t.Run(kind, func(t *testing.T) {
			proxied := make(chan string, 8)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proxied <- r.Method + " " + r.URL.String() + " Authorization=" + r.Header.Get("Authorization")
				w.WriteHeader(http.StatusAccepted)
			}))
			t.Cleanup(proxy.Close)
			proxyURL, err := url.Parse(proxy.URL)
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
			cfg := storedToken(t, meshBase)
			cfg.AllowPlainHTTP = true

			err = sendWithOAuth(t, kind, meshBase, client, cfg)

			close(proxied)
			for request := range proxied {
				if strings.Contains(request, "Bearer") {
					t.Errorf("the proxy received %s; an access token must never reach it", request)
				}
			}
			if !errors.Is(err, ErrInsecureResource) {
				t.Errorf("the send ended with %v; want ErrInsecureResource", err)
			}
		})
	}
}

// meshRedirect serves meshBase: every request to /mcp is redirected to
// target on the same origin, and every other request is recorded and
// accepted. client dials every host to it but proxy, which its Proxy names
// for target alone; a nil proxy names none.
func meshRedirect(t *testing.T, target string, proxy *url.URL) (<-chan string, *http.Client) {
	t.Helper()
	got := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			http.Redirect(w, r, target, http.StatusTemporaryRedirect)
			return
		}
		got <- r.URL.Path + " Authorization=" + r.Header.Get("Authorization")
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	addr := server.Listener.Addr().String()
	return got, &http.Client{Transport: &http.Transport{
		Proxy: func(r *http.Request) (*url.URL, error) {
			if proxy != nil && r.URL.Path == target {
				return proxy, nil
			}
			return nil, nil
		},
		DialContext: func(ctx context.Context, network, to string) (net.Conn, error) {
			if proxy != nil && to == proxy.Host {
				return (&net.Dialer{}).DialContext(ctx, network, to)
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}
}

// A redirect a server sends stays on its origin, the hop AllowPlainHTTP
// vouches for, so it is followed with the token; the plain-http half of the
// redirect refusal goes with the flag.
func TestAllowPlainHTTPFollowsARedirectOnTheOrigin(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		t.Run(kind, func(t *testing.T) {
			got, client := meshRedirect(t, "/mcp/", nil)
			cfg := storedToken(t, meshBase)
			cfg.AllowPlainHTTP = true

			err := sendWithOAuth(t, kind, meshBase, client, cfg)

			select {
			case line := <-got:
				if line != "/mcp/ Authorization=Bearer at-secret" {
					t.Fatalf("the redirect target received %q (error %v); want the token on the origin", line, err)
				}
			default:
				t.Fatalf("the redirect was not followed: %v", err)
			}
		})
	}
}

// A redirect on the origin whose target the caller's Proxy sends through a
// proxy is refused with the flag as without it: the token, which went to
// the first hop because of the flag, must not reach the proxy.
func TestAllowPlainHTTPStillRefusesARedirectThroughAProxy(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		t.Run(kind, func(t *testing.T) {
			proxied := make(chan string, 8)
			proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proxied <- r.Method + " " + r.URL.String() + " Authorization=" + r.Header.Get("Authorization")
				w.WriteHeader(http.StatusAccepted)
			}))
			t.Cleanup(proxyServer.Close)
			proxyURL, err := url.Parse(proxyServer.URL)
			if err != nil {
				t.Fatal(err)
			}
			_, client := meshRedirect(t, "/proxied", proxyURL)
			cfg := storedToken(t, meshBase)
			cfg.AllowPlainHTTP = true

			err = sendWithOAuth(t, kind, meshBase, client, cfg)

			close(proxied)
			for request := range proxied {
				if strings.Contains(request, "Bearer") {
					t.Errorf("the proxy received %s; an access token must never reach it", request)
				}
			}
			if !errors.Is(err, ErrInsecureResource) {
				t.Errorf("the redirect was followed with %v; want ErrInsecureResource", err)
			}
		})
	}
}

// AllowPlainHTTP vouches for the origin the application named, not for a
// redirect off it: another port, a subdomain (for which Go's client keeps
// Authorization) or the https upgrade of the same host is refused, and its
// target never sees the token.
func TestAllowPlainHTTPStillRefusesARedirectOffTheOrigin(t *testing.T) {
	for _, target := range []string{
		"http://svc.ns:9090/elsewhere",
		"http://api.svc.ns:8080/elsewhere",
		"https://svc.ns:8080/elsewhere",
	} {
		for _, kind := range []string{"Streamable HTTP", "SSE"} {
			t.Run(kind+" "+target, func(t *testing.T) {
				got, client := meshRedirect(t, target, nil)
				cfg := storedToken(t, meshBase)
				cfg.AllowPlainHTTP = true

				err := sendWithOAuth(t, kind, meshBase, client, cfg)

				select {
				case line := <-got:
					t.Fatalf("the redirect target received %q (error %v); want the redirect refused", line, err)
				default:
				}
				if !errors.Is(err, ErrRedirectLeavesOrigin) {
					t.Fatalf("the send ended with %v; want ErrRedirectLeavesOrigin", err)
				}
			})
		}
	}
}

// GetAuthorizationHeader holds the token to the rule the transports hold it
// to, for the URL the handler is bound to (SetBaseURL): no token for plain
// http to a host that is not loopback unless AllowPlainHTTP says so. A
// handler bound to no URL returns its token as before.
func TestGetAuthorizationHeaderRefusesAPlainHTTPBaseURL(t *testing.T) {
	for _, tt := range []struct {
		name, base string
		allow      bool
		refused    bool
	}{
		{name: "plain http", base: "http://mcp.corp.example/mcp", refused: true},
		{name: "plain http with AllowPlainHTTP", base: meshBase, allow: true},
		{name: "https", base: "https://mcp.example/mcp"},
		{name: "loopback http", base: "http://127.0.0.1:8080/mcp"},
		{name: "no base URL", base: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := storedToken(t, tt.base)
			cfg.AllowPlainHTTP = tt.allow
			handler := NewOAuthHandler(cfg)
			if tt.base != "" {
				handler.SetBaseURL(tt.base)
			}

			header, err := handler.GetAuthorizationHeader(t.Context())

			if tt.refused {
				if !errors.Is(err, ErrInsecureResource) || header != "" {
					t.Fatalf("GetAuthorizationHeader = %q, %v; want ErrInsecureResource and no header", header, err)
				}
				return
			}
			if err != nil || header != "Bearer at-secret" {
				t.Fatalf("GetAuthorizationHeader = %q, %v; want %q", header, err, "Bearer at-secret")
			}
		})
	}
}

// GetAuthorizationHeader hands out a token only for the binding it read and
// checked. A handler bound to no URL, bound to one while its token is read,
// answers ErrOAuthAuthorizationRequired, as a bound handler moved to another
// URL does: the token is checked, in one snapshot, against the binding the
// plain-http check was made for, so none goes out for a binding that was not
// checked, over plain http or not.
func TestGetAuthorizationHeaderRefusesAHandlerBoundWhileItRuns(t *testing.T) {
	for name, base := range map[string]string{"plain http": "http://mcp.corp.example/mcp", "https": "https://mcp.example/mcp"} {
		t.Run(name, func(t *testing.T) {
			cfg := storedToken(t, base)
			store := &gatedReadStore{TokenStore: cfg.TokenStore, gate: 1, entered: make(chan struct{}), release: make(chan struct{})}
			cfg.TokenStore = store
			handler := NewOAuthHandler(cfg)

			type answer struct {
				header string
				err    error
			}
			done := make(chan answer, 1)
			go func() {
				header, err := handler.GetAuthorizationHeader(t.Context())
				done <- answer{header, err}
			}()
			<-store.entered
			handler.SetBaseURL(base)
			close(store.release)
			got := <-done

			if got.header != "" || !errors.Is(got.err, ErrOAuthAuthorizationRequired) {
				t.Fatalf("GetAuthorizationHeader = %q, %v; want ErrOAuthAuthorizationRequired and no header", got.header, got.err)
			}
		})
	}
}
