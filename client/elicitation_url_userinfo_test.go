package client

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
)

// credentialedURLs are web addresses that carry userinfo. The user is shown
// a host to judge (ClientFeatures.md rows 13-14), and "trusted@evil" puts a
// trusted name before the host the browser goes to; a server puts no
// credentials in the url either (row 15). So a URL-mode elicitation's url
// carries no userinfo, whatever it holds.
var credentialedURLs = map[string]string{
	"a trusted name before the host": "https://good.example@evil.example/",
	"a user and a password":          "https://user:pass@auth.example.com/consent",
	"an empty userinfo":              "https://@auth.example.com/consent",
	"http to localhost":              "http://admin@localhost:8080/consent",
}

// On the multi round-trip path a URL-mode elicitation whose url carries
// userinfo fails the call before the handler sees it.
func TestAURLElicitationWithUserinfoNeverReachesTheHandler(t *testing.T) {
	for name, raw := range credentialedURLs {
		t.Run(name, func(t *testing.T) {
			handler := &countingElicitationHandler{}
			tr := &scriptedTransport{respond: elicitationScript(mcp.ElicitationParams{Mode: mcp.ElicitationModeURL, Message: "sign in", URL: raw})}
			c := connectScripted(t, tr, WithElicitationHandler(handler), urlModeDeclared)

			_, err := c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "ask"}})

			if err == nil || !strings.Contains(err.Error(), "invalid elicitation params") || handler.calls.Load() != 0 {
				t.Fatalf("url %q: handler called %d times, call error %v; want the elicitation refused as invalid before the handler",
					raw, handler.calls.Load(), err)
			}
		})
	}
}

// On the handshake-era path a server's elicitation/create whose url carries
// userinfo is answered on the wire with invalid params and never reaches the
// handler.
func TestAHandshakeEraURLElicitationWithUserinfoIsAnsweredInvalid(t *testing.T) {
	handler := &countingElicitationHandler{}
	p := newPipePeer(t, WithElicitationHandler(handler), urlModeDeclared)
	id := 0
	for name, raw := range credentialedURLs {
		t.Run(name, func(t *testing.T) {
			id++
			line, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "elicitation/create",
				"params": map[string]any{"mode": "url", "message": "sign in", "url": raw}})
			if err != nil {
				t.Fatal(err)
			}
			before := handler.calls.Load()
			if _, err := p.write.Write(append(line, '\n')); err != nil {
				t.Fatal(err)
			}
			response := p.next()
			details, _ := response["error"].(map[string]any)
			code, _ := details["code"].(float64)
			message, _ := details["message"].(string)
			if int(code) != mcp.INVALID_PARAMS || !strings.HasPrefix(message, "invalid elicitation params") || handler.calls.Load() != before {
				t.Fatalf("url %q: answered %v, handler called %d times; want error %d \"invalid elicitation params...\" before the handler",
					raw, response, handler.calls.Load()-before, mcp.INVALID_PARAMS)
			}
		})
	}
}
