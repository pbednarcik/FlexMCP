package mcp

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Params written straight into the encoder are MarshalJSON's bytes, or fail
// where it fails: alone, inside a notification, and through encoders with
// options of their own, which get MarshalJSON's bytes.
func TestNotificationParamsMarshalJSONToWritesMarshalJSON(t *testing.T) {
	cases := map[string]NotificationParams{
		"zero":                {},
		"empty":               {Meta: map[string]any{}, AdditionalFields: map[string]any{}},
		"progress":            {AdditionalFields: map[string]any{"progressToken": "p-1", "progress": 3, "total": 10, "message": "<step>"}},
		"tagged":              {Meta: map[string]any{"io.modelcontextprotocol/subscriptionId": 7}, AdditionalFields: map[string]any{}},
		"meta clash":          {Meta: map[string]any{"a": 1}, AdditionalFields: map[string]any{"_meta": "dropped", "b": 2}},
		"meta only in fields": {AdditionalFields: map[string]any{"_meta": map[string]any{"x": 1}}},
		"nil meta value":      {Meta: map[string]any{"k": nil}},
	}
	for _, shape := range writeAnyShapes() {
		cases["value "+shape.name] = NotificationParams{AdditionalFields: map[string]any{"v": shape.v, "a": 1}}
		cases["meta "+shape.name] = NotificationParams{Meta: map[string]any{"v": shape.v}}
	}
	for name, p := range cases {
		t.Run(name, func(t *testing.T) {
			want, wantErr := p.MarshalJSON()
			got, gotErr := json.Marshal(p)
			require.Equal(t, wantErr != nil, gotErr != nil, "%v, %v", wantErr, gotErr)
			assert.Equal(t, string(want), string(got))
			if wantErr != nil {
				return
			}

			n := JSONRPCNotification{JSONRPC: JSONRPC_VERSION, Method: "notifications/progress", Params: p}
			wantWhole := `{"jsonrpc":"2.0","method":"notifications/progress","params":` + string(want) + `}`
			if p.Meta == nil && p.AdditionalFields == nil {
				wantWhole = `{"jsonrpc":"2.0","method":"notifications/progress"}`
			}
			gotWhole, err := json.Marshal(&n)
			require.NoError(t, err)
			assert.Equal(t, wantWhole, string(gotWhole), "inside a notification")

			for _, opts := range []jsonv2.Options{jsontext.Multiline(true), jsonv2.Deterministic(false), jsontext.EscapeForHTML(false)} {
				var wantBuf, gotBuf bytes.Buffer
				require.NoError(t, jsonv2.MarshalWrite(&wantBuf, jsontext.Value(want), opts))
				require.NoError(t, jsonv2.MarshalWrite(&gotBuf, p, opts))
				assert.Equal(t, wantBuf.String(), gotBuf.String(), "with %v", opts)
			}
		})
	}
}

// Params written into the server's encoder build no map of their own and
// copy no value to address it.
func TestNotificationParamsMarshalJSONToAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	n := &JSONRPCNotification{
		JSONRPC: JSONRPC_VERSION,
		Method:  "notifications/progress",
		Params:  NotificationParams{AdditionalFields: map[string]any{"progressToken": "p-1", "progress": 1, "total": 2}},
	}
	enc := json.NewEncoder(io.Discard)
	allocs := testing.AllocsPerRun(1000, func() { _ = enc.Encode(n) })
	assert.LessOrEqual(t, allocs, 0.0, "allocations per notification written")
}
