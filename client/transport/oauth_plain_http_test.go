package transport

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// authorizationRecorder is a server that records the Authorization header
// of every request it gets, and a client whose every connection, whatever
// host it names, is dialled to that server.
func authorizationRecorder(t *testing.T) (<-chan string, *http.Client) {
	t.Helper()
	got := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	addr := server.Listener.Addr().String()
	return got, &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}
}

// storedToken is an OAuth configuration whose store holds a valid token
// issued for base.
func storedToken(t *testing.T, base string) OAuthConfig {
	t.Helper()
	store := NewMemoryTokenStore()
	token := &Token{AccessToken: "at-secret", TokenType: "Bearer", Resource: base, Issuer: "https://as.example", ExpiresAt: time.Now().Add(time.Hour)}
	if err := store.SaveToken(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	return OAuthConfig{ClientID: "c", TokenStore: store, ClientIssuer: "https://as.example"}
}

// sendWithToken sends one message to base over a transport with a stored
// token, Streamable HTTP or the SSE transport, and returns its error.
func sendWithToken(t *testing.T, kind, base string, client *http.Client) error {
	t.Helper()
	return sendWithOAuth(t, kind, base, client, storedToken(t, base))
}

// sendWithOAuth is sendWithToken with the OAuth configuration cfg.
func sendWithOAuth(t *testing.T, kind, base string, client *http.Client, cfg OAuthConfig) error {
	t.Helper()
	switch kind {
	case "Streamable HTTP":
		tr, err := NewStreamableHTTP(base, WithHTTPBasicClient(client), WithHTTPOAuth(cfg))
		if err != nil {
			t.Fatal(err)
		}
		defer tr.Close()
		return tr.SendNotification(t.Context(), mcp.JSONRPCNotification{JSONRPC: "2.0", Method: "notifications/initialized"})
	default:
		tr, err := NewSSE(base, WithHTTPClient(client), WithOAuth(cfg))
		if err != nil {
			t.Fatal(err)
		}
		defer tr.Close()
		return tr.Start(t.Context())
	}
}

// An access token travels only over TLS, or to a loopback host (MCP
// authorization, Communication Security: implementations follow OAuth 2.1
// section 1.5). On an http URL whose host is not loopback anyone on the path
// reads the bearer token, so neither transport attaches it there: the
// request is refused with ErrInsecureResource. The host is dialled to a test
// listener, so a request that went out would be seen.
func TestAnOAuthTokenIsNotSentOverPlainHTTPToAHostThatIsNotLoopback(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		for _, base := range []string{
			"http://mcp.corp.example/mcp",
			"http://10.1.2.3/mcp",
			"http://[fd00::1]/mcp",
			"http://localhost.example/mcp",
			"HTTP://mcp.corp.example/mcp",
			"http://[::ffff:10.1.2.3]/mcp",
			// Go's proxy exemption takes only the lower-case name, so these
			// reach any proxy the environment names.
			"http://LocalHost:8080/mcp",
			"http://LOCALHOST/mcp",
			"http://localhost./mcp",
		} {
			t.Run(kind+" "+base, func(t *testing.T) {
				got, client := authorizationRecorder(t)

				err := sendWithToken(t, kind, base, client)

				select {
				case header := <-got:
					if header != "" {
						t.Fatalf("the server received Authorization=%q over plain http (error %v); want the token kept back", header, err)
					}
				default:
				}
				if !errors.Is(err, ErrInsecureResource) {
					t.Fatalf("the send ended with %v; want ErrInsecureResource", err)
				}
			})
		}
	}
}

// Control: a loopback http server still gets the token, as local development
// needs; loopback is the exception OAuth 2.1 section 1.5 makes for http.
func TestAnOAuthTokenStillGoesToALoopbackHTTPServer(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		for _, base := range []string{
			"http://localhost/mcp",
			"http://localhost:8080/mcp",
			"http://127.0.0.1/mcp",
			"http://127.5.6.7/mcp",
			"http://[::1]/mcp",
			"http://[::ffff:127.0.0.1]/mcp",
			"HTTP://localhost/mcp",
		} {
			t.Run(kind+" "+base, func(t *testing.T) {
				got, client := authorizationRecorder(t)

				err := sendWithToken(t, kind, base, client)

				select {
				case header := <-got:
					if header != "Bearer at-secret" {
						t.Fatalf("the loopback server received Authorization=%q (error %v); want %q", header, err, "Bearer at-secret")
					}
				default:
					t.Fatalf("no request reached the loopback server: %v", err)
				}
			})
		}
	}
}

// A request refused for plain http spends no refresh: the refusal comes
// before the token is read, so an expired token's refresh token, which an
// authorization server may rotate on use, is not redeemed for a request that
// is then refused anyway. The loopback row shows that the same configuration
// does refresh where the token may travel.
func TestAnExpiredOAuthTokenIsNotRefreshedForARefusedRequest(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		for _, tt := range []struct {
			base      string
			refreshes int32
		}{
			{base: "http://mcp.corp.example/mcp"},
			{base: "http://127.0.0.1/mcp", refreshes: 1},
		} {
			t.Run(kind+" "+tt.base, func(t *testing.T) {
				server := newRefreshServer(t, singleUseTokens(0))
				store := NewMemoryTokenStore()
				err := store.SaveToken(t.Context(), &Token{AccessToken: "old-access", TokenType: "Bearer", RefreshToken: "single-use",
					Resource: tt.base, Issuer: server.URL, ExpiresAt: time.Now().Add(-time.Minute)})
				if err != nil {
					t.Fatal(err)
				}
				cfg := OAuthConfig{ClientID: "client", TokenStore: store, AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server"}
				_, client := authorizationRecorder(t)

				err = sendWithOAuth(t, kind, tt.base, client, cfg)

				if tt.refreshes == 0 && !errors.Is(err, ErrInsecureResource) {
					t.Fatalf("the send ended with %v; want ErrInsecureResource", err)
				}
				if got := server.refreshes.Load(); got != tt.refreshes {
					t.Fatalf("the token endpoint got %d refresh requests (error %v); want %d", got, err, tt.refreshes)
				}
			})
		}
	}
}
