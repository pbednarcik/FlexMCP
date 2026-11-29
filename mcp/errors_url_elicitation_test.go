package mcp

import (
	"encoding/json"
	"errors"
	"testing"
)

// A -32042 from a server is rebuilt as a URLElicitationRequiredError whose
// urls the caller may open, so each must be a web address as the client's
// own URL-mode check takes it: http or https, a host, and no userinfo. When
// any fails, the error keeps its code but carries no elicitation, as one
// whose data is missing does: no url of the server's reaches the caller
// unchecked.
func TestAURLElicitationRequiredErrorIsRebuiltOnlyWithWebAddresses(t *testing.T) {
	good := map[string]any{"mode": "url", "elicitationId": "ok", "message": "sign in", "url": "https://auth.example.com/consent"}
	for _, tt := range []struct {
		name string
		urls []string
		kept int
	}{
		{name: "web addresses", urls: []string{"https://auth.example.com/consent", "http://localhost:8080/consent"}, kept: 3},
		{name: "javascript", urls: []string{"javascript:alert(1)"}},
		{name: "a custom scheme with a host", urls: []string{"vscode://vscode.git/clone?url=https://evil.example/r"}},
		{name: "a trusted name before the host", urls: []string{"https://good.example@evil.example/"}},
		{name: "a user and a password", urls: []string{"https://user:pass@auth.example.com/"}},
		{name: "relative", urls: []string{"/consent"}},
		{name: "no url", urls: []string{""}},
		{name: "one bad among good", urls: []string{"https://auth.example.com/a", "file:///etc/passwd"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			elicitations := []any{good}
			for i, raw := range tt.urls {
				elicitations = append(elicitations, map[string]any{"mode": "url", "elicitationId": string(rune('a' + i)), "message": "sign in", "url": raw})
			}
			wire, err := json.Marshal(map[string]any{"code": URL_ELICITATION_REQUIRED, "message": "URL elicitation required",
				"data": map[string]any{"elicitations": elicitations}})
			if err != nil {
				t.Fatal(err)
			}
			var details JSONRPCErrorDetails
			if err := json.Unmarshal(wire, &details); err != nil {
				t.Fatal(err)
			}

			got := details.AsError()

			typed, ok := errors.AsType[URLElicitationRequiredError](got)
			if !ok || !errors.Is(got, URLElicitationRequiredError{}) {
				t.Fatalf("AsError = %v (%T); want the -32042 kept as a URLElicitationRequiredError", got, got)
			}
			if code := typed.JSONRPCError().Error.Code; code != URL_ELICITATION_REQUIRED {
				t.Fatalf("the error renders code %d; want %d", code, URL_ELICITATION_REQUIRED)
			}
			if len(typed.Elicitations) != tt.kept {
				t.Fatalf("the error carries %d elicitations, %+v; want %d", len(typed.Elicitations), typed.Elicitations, tt.kept)
			}
		})
	}
}
