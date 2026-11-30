package transport

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
)

// tokenTravelChild names the mode TestTokenTravelChildProcess runs in, in a
// child process of this test binary. http.ProxyFromEnvironment reads the
// environment once per process, so a test that needs it to see a proxy runs
// it in a process of its own, whatever ran before it in this one.
const tokenTravelChild = "FLEXMCP_TOKEN_TRAVEL_CHILD"

// tokenTravelCommand is this test binary run as a child in mode, its
// environment naming proxy as the http proxy and exempting no host.
func tokenTravelCommand(mode, proxy string, env ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestTokenTravelChildProcess$", "-test.count=1")
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) {
		case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "REQUEST_METHOD", tokenTravelChild:
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	cmd.Env = append(cmd.Env, tokenTravelChild+"="+mode, "HTTP_PROXY="+proxy, "NO_PROXY=")
	cmd.Env = append(cmd.Env, env...)
	return cmd
}

// TestTokenTravelChildProcess is the child the two tests below run; without
// tokenTravelChild in its environment it does nothing.
//
//   - send: each base in FLEXMCP_TOKEN_TRAVEL_BASES gets one message from
//     each transport on its default client, with a stored token for it.
//   - dial: each line on stdin, a quoted URL, is answered with the quoted
//     address the default proxy rule makes a request to it dial.
//   - default-transport: http.DefaultTransport is replaced with one whose
//     Proxy names the environment's proxy for every request, and each
//     transport, on a client with no Transport of its own, sends a message
//     with a stored token to a plain-http localhost server.
func TestTokenTravelChildProcess(t *testing.T) {
	switch os.Getenv(tokenTravelChild) {
	case "default-transport":
		proxyURL, err := url.Parse(os.Getenv("HTTP_PROXY"))
		if err != nil {
			t.Fatal(err)
		}
		http.DefaultTransport = &http.Transport{Proxy: http.ProxyURL(proxyURL)}
		for _, kind := range []string{"Streamable HTTP", "SSE"} {
			if err := sendWithToken(t, kind, "http://localhost:8080/mcp", &http.Client{}); !errors.Is(err, ErrInsecureResource) {
				t.Errorf("%s: the send ended with %v; want ErrInsecureResource", kind, err)
			}
		}
	case "send":
		for base := range strings.SplitSeq(os.Getenv("FLEXMCP_TOKEN_TRAVEL_BASES"), " ") {
			streamable, err := NewStreamableHTTP(base, WithHTTPOAuth(storedToken(t, base)))
			if err != nil {
				t.Fatal(err)
			}
			err = streamable.SendNotification(t.Context(), mcp.JSONRPCNotification{JSONRPC: "2.0", Method: "notifications/initialized"})
			t.Logf("Streamable HTTP %s: %v", base, err)
			_ = streamable.Close()
			sse, err := NewSSE(base, WithOAuth(storedToken(t, base)))
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("SSE %s: %v", base, sse.Start(t.Context()))
			_ = sse.Close()
		}
	case "dial":
		in := bufio.NewScanner(os.Stdin)
		in.Buffer(nil, 1<<20)
		for in.Scan() {
			raw, err := strconv.Unquote(in.Text())
			if err != nil {
				t.Fatal(err)
			}
			fmt.Println(strconv.Quote(dialledFor(raw)))
		}
		if err := in.Err(); err != nil {
			t.Fatal(err)
		}
	}
}

// dialledFor is the address a request to rawURL dials on a transport with
// the default proxy rule, or "" when none is dialled.
func dialledFor(rawURL string) string {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return ""
	}
	var dialled string
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			dialled = addr
			return nil, errors.New("not dialled")
		},
	}
	_, _ = tr.RoundTrip(req)
	return dialled
}

// The rule an OAuth token travels by is the rule the request is dialled by:
// with an http proxy in the environment, Go dials directly only the
// lower-case name localhost and loopback IP literals, so only those get a
// token over http. LOCALHOST is the same host by DNS but not by Go's proxy
// exemption, and the proxy would read the token in clear.
func TestAnOAuthTokenIsNeverSentToAProxyTheEnvironmentNames(t *testing.T) {
	var mu sync.Mutex
	var proxied []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxied = append(proxied, r.Method+" "+r.URL.String()+" Authorization="+r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer proxy.Close()
	direct := make(chan string, 64)
	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusAccepted)
	}))
	defer loopback.Close()
	_, port, _ := net.SplitHostPort(loopback.Listener.Addr().String())

	var bases []string
	for _, host := range []string{"localhost", "127.0.0.1", "[::ffff:127.0.0.1]", "LOCALHOST", "LocalHost", "localhost."} {
		bases = append(bases, "http://"+host+":"+port+"/mcp")
	}
	cmd := tokenTravelCommand("send", proxy.URL, "FLEXMCP_TOKEN_TRAVEL_BASES="+strings.Join(bases, " "))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the child process failed: %v\n%s", err, out)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, line := range proxied {
		if !strings.HasSuffix(line, "Authorization=") {
			t.Errorf("the proxy received %s; an access token must never reach it", line)
		}
	}
	close(direct)
	tokens := 0
	for header := range direct {
		if header == "Bearer at-secret" {
			tokens++
		}
	}
	if tokens == 0 {
		t.Fatalf("no token reached the loopback server directly, so the child sent none; its output:\n%s", out)
	}
}

// Differential: for every URL the token rule lets a token go to over http,
// the default proxy rule, with a proxy in the environment, dials a loopback
// address. The child process answers what is dialled, under Go's own rule.
func FuzzTokenTravel(f *testing.F) {
	for _, s := range []string{
		"http://localhost", "http://LOCALHOST:80/x", "http://LocalHost:8080/mcp", "http://127.0.0.1", "http://[::1]:8/",
		"http://[::ffff:127.0.0.1]/", "http://[::ffff:7f00:1]", "http://127.0.0.2", "http://localhost.", "http://LOCALHOST.:1/",
		"http://localhost@evil", "http://evil@localhost", "http://evil@LOCALHOST", "http://lſ/", "http://localhoſt/", "https://x/",
		"http://[::1%25lo0]/", "http://0x7f.1", "http://127.1", "http://localhost:80\\@evil", "http://localhost%2e/",
		"http://[0:0:0:0:0:0:0:1]/", "http://[::127.0.0.1]/", "http://1.1.1.1\\@localhost/", "http://localhost。/",
		"http://localhost．/", "http://ｌocalhost/", "HTTP://LOCALHOST/", "http://[::ffff:10.1.2.3]/",
	} {
		f.Add(s)
	}
	cmd := tokenTravelCommand("dial", "http://proxy.example:3128")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		f.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		f.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})
	answers := bufio.NewReader(stdout)
	var mu sync.Mutex
	dialled := func(t *testing.T, raw string) string {
		mu.Lock()
		defer mu.Unlock()
		if _, err := io.WriteString(stdin, strconv.Quote(raw)+"\n"); err != nil {
			t.Fatal(err)
		}
		line, err := answers.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		addr, err := strconv.Unquote(strings.TrimSuffix(line, "\n"))
		if err != nil {
			t.Fatalf("the child answered %q: %v", line, err)
		}
		return addr
	}

	f.Fuzz(func(t *testing.T, s string) {
		if !tokenMayTravelTo(s) || !strings.HasPrefix(strings.ToLower(s), "http:") {
			return
		}
		addr := dialled(t, s)
		if addr == "" {
			return
		}
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}
		if i := strings.IndexByte(host, '%'); i >= 0 {
			host = host[:i]
		}
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			return
		}
		t.Fatalf("tokenMayTravelTo(%q) is true, but its request dials %q", s, addr)
	})
}

// A redirect within the origin keeps the request's headers, its token too,
// and Go compares the origin's host in any case: a redirect from localhost
// to LOCALHOST is followed with the token, through any proxy the
// environment names. So a redirect a token could not travel to is refused.
func TestAnOAuthTokenIsNotRedirectedToAHostItMayNotTravelTo(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		t.Run(kind, func(t *testing.T) {
			got := make(chan string, 16)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got <- r.Host + " " + r.Header.Get("Authorization")
				if strings.HasPrefix(r.Host, "localhost:") {
					http.Redirect(w, r, "http://LOCALHOST:"+r.Host[len("localhost:"):]+r.URL.Path, http.StatusTemporaryRedirect)
					return
				}
				w.WriteHeader(http.StatusAccepted)
			}))
			defer server.Close()
			addr := server.Listener.Addr().String()
			_, port, _ := net.SplitHostPort(addr)
			client := &http.Client{Transport: &http.Transport{
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, addr)
				},
			}}

			err := sendWithToken(t, kind, "http://localhost:"+port+"/mcp", client)

			close(got)
			for line := range got {
				if !strings.HasPrefix(line, "localhost:") && strings.Contains(line, "Bearer") {
					t.Errorf("the redirect target received %q; want the redirect refused", line)
				}
			}
			if !errors.Is(err, ErrInsecureResource) {
				t.Errorf("the send ended with %v; want ErrInsecureResource", err)
			}
		})
	}
}

// ErrInsecureResource names the URL refused without its password.
func TestErrInsecureResourceRedactsThePassword(t *testing.T) {
	err := sendWithToken(t, "Streamable HTTP", "http://user:hunter2@mcp.corp.example/mcp", &http.Client{Transport: refusingTransport{}})
	if !errors.Is(err, ErrInsecureResource) {
		t.Fatalf("the send ended with %v; want ErrInsecureResource", err)
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("the error %q prints the password", err)
	}
	if !strings.Contains(err.Error(), "http://user:xxxxx@mcp.corp.example/mcp") {
		t.Fatalf("the error %q does not name the URL refused", err)
	}
}

// refusingTransport fails every request it is given, so a test sees that
// none was sent.
type refusingTransport struct{}

func (refusingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no request is sent in this test")
}

// A caller's own transport may name a proxy for a loopback host too, as
// http.ProxyURL does for every request: an access token for http://localhost
// would reach that proxy in clear. With an *http.Transport, its Proxy is
// asked, and a request it proxies over plain http carries no token.
func TestAnOAuthTokenIsNeverSentToAProxyTheCallersTransportNames(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		t.Run(kind, func(t *testing.T) {
			var mu sync.Mutex
			var seen []string
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				seen = append(seen, r.Method+" "+r.URL.String()+" Authorization="+r.Header.Get("Authorization"))
				mu.Unlock()
				w.WriteHeader(http.StatusAccepted)
			}))
			t.Cleanup(proxy.Close)
			proxyURL, err := url.Parse(proxy.URL)
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

			err = sendWithToken(t, kind, "http://localhost:8080/mcp", client)
			mu.Lock()
			defer mu.Unlock()
			for _, request := range seen {
				if strings.Contains(request, "Bearer") {
					t.Errorf("the proxy received %s; an access token must never reach it", request)
				}
			}
			if !errors.Is(err, ErrInsecureResource) {
				t.Errorf("the request failed with %v; want ErrInsecureResource", err)
			}
		})
	}
}

// A client with no Transport of its own goes through http.DefaultTransport,
// which a caller may have replaced with one that proxies loopback hosts too:
// its Proxy is asked as an explicit Transport's is. The child process
// replaces it, so no other test sees the change.
func TestAnOAuthTokenIsNeverSentToAProxyTheDefaultTransportNames(t *testing.T) {
	var mu sync.Mutex
	var proxied []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxied = append(proxied, r.Method+" "+r.URL.String()+" Authorization="+r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer proxy.Close()
	out, err := tokenTravelCommand("default-transport", proxy.URL).CombinedOutput()
	if err != nil {
		t.Fatalf("the child process failed: %v\n%s", err, out)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, line := range proxied {
		if strings.Contains(line, "Bearer") {
			t.Errorf("the proxy received %s; an access token must never reach it", line)
		}
	}
}

// Over https a proxy only tunnels the connection (CONNECT), and the token
// travels inside the TLS session it cannot read: a send through the
// caller's proxy to an https server is not refused, and carries its token.
func TestAnOAuthTokenGoesThroughAConnectTunnelToAnHTTPSServer(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		t.Run(kind, func(t *testing.T) {
			var gotAuth atomic.Value
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth.Store(r.Header.Get("Authorization"))
				if kind == "SSE" && r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "event: endpoint\ndata: /mcp\n\n")
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				w.WriteHeader(http.StatusAccepted)
			}))
			t.Cleanup(server.Close)
			var connects, plain atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodConnect {
					plain.Add(1)
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				connects.Add(1)
				up, err := net.Dial("tcp", r.Host)
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.WriteHeader(http.StatusOK)
				// Hijack sends the 200 before it stops the server's read
				// of the connection, so that read may already hold the
				// first byte of the client's TLS handshake: it is in the
				// returned reader, and the tunnel reads the client from it.
				down, rw, err := w.(http.Hijacker).Hijack()
				if err != nil {
					_ = up.Close()
					return
				}
				go func() { _, _ = io.Copy(up, rw.Reader); _ = up.Close() }()
				go func() { _, _ = io.Copy(down, up); _ = down.Close() }()
			}))
			t.Cleanup(proxy.Close)
			proxyURL, err := url.Parse(proxy.URL)
			if err != nil {
				t.Fatal(err)
			}
			pool := x509.NewCertPool()
			pool.AddCert(server.Certificate())
			client := &http.Client{Transport: &http.Transport{
				Proxy:           http.ProxyURL(proxyURL),
				TLSClientConfig: &tls.Config{RootCAs: pool},
			}}

			if err := sendWithToken(t, kind, server.URL+"/mcp", client); err != nil {
				t.Fatalf("the send through a CONNECT tunnel failed: %v (CONNECTs %d, plain requests %d)", err, connects.Load(), plain.Load())
			}
			if connects.Load() == 0 || plain.Load() != 0 {
				t.Errorf("the proxy got %d CONNECTs and %d plain requests; want the request tunnelled", connects.Load(), plain.Load())
			}
			if auth, _ := gotAuth.Load().(string); auth != "Bearer at-secret" {
				t.Errorf("the server got Authorization %q; want the stored token", auth)
			}
		})
	}
}

// A caller's Proxy may name a proxy for one path of the server and not for
// another, so a redirect on the origin, which keeps the token, is refused
// when its target goes through a proxy over plain http.
func TestAnOAuthTokenIsNotRedirectedThroughTheCallersProxy(t *testing.T) {
	for _, kind := range []string{"Streamable HTTP", "SSE"} {
		t.Run(kind, func(t *testing.T) {
			proxied := make(chan string, 8)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proxied <- r.Method + " " + r.URL.String() + " Authorization=" + r.Header.Get("Authorization")
				w.WriteHeader(http.StatusAccepted)
			}))
			t.Cleanup(proxy.Close)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/proxied", http.StatusTemporaryRedirect)
			}))
			t.Cleanup(server.Close)
			proxyURL, err := url.Parse(proxy.URL)
			if err != nil {
				t.Fatal(err)
			}
			_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
			client := &http.Client{Transport: &http.Transport{
				Proxy: func(r *http.Request) (*url.URL, error) {
					if r.URL.Path == "/proxied" {
						return proxyURL, nil
					}
					return nil, nil
				},
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					if addr != proxyURL.Host {
						addr = server.Listener.Addr().String()
					}
					return (&net.Dialer{}).DialContext(ctx, network, addr)
				},
			}}

			err = sendWithToken(t, kind, "http://localhost:"+port+"/mcp", client)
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
