package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// notificationParamsByMap encodes p as MarshalJSON did for every params: the
// fields and the _meta gathered into one map of its own, the fields' _meta
// dropped.
func notificationParamsByMap(p NotificationParams) ([]byte, error) {
	m := make(map[string]any)
	if p.Meta != nil {
		m["_meta"] = p.Meta
	}
	for k, v := range p.AdditionalFields {
		if k != "_meta" {
			m[k] = v
		}
	}
	return json.Marshal(m)
}

// Params are encoded as they were through a map of their own, with or
// without a _meta to add or drop, whatever their fields hold: alone, and
// inside a notification.
func TestNotificationParamsMarshalAsByMap(t *testing.T) {
	cases := []struct {
		name   string
		params NotificationParams
	}{
		{"nothing", NotificationParams{}},
		{"no fields", NotificationParams{AdditionalFields: map[string]any{}}},
		{"fields", NotificationParams{AdditionalFields: map[string]any{"progressToken": "p-1", "progress": 1, "<k>": "<v>"}}},
		{"fields with a _meta", NotificationParams{AdditionalFields: map[string]any{"_meta": map[string]any{"x": 1}, "level": "info"}}},
		{"a _meta field alone", NotificationParams{AdditionalFields: map[string]any{"_meta": nil}}},
		{"_meta", NotificationParams{Meta: map[string]any{"a": 1}}},
		{"an empty _meta", NotificationParams{Meta: map[string]any{}, AdditionalFields: map[string]any{"a": 1}}},
		{"_meta and fields", NotificationParams{Meta: map[string]any{"a": 1}, AdditionalFields: map[string]any{"b": 2}}},
		{"_meta and a _meta field", NotificationParams{Meta: map[string]any{"a": 1}, AdditionalFields: map[string]any{"_meta": "dropped", "b": 2}}},
	}
	for _, shape := range writeAnyShapes() {
		cases = append(cases, struct {
			name   string
			params NotificationParams
		}{"field " + shape.name, NotificationParams{AdditionalFields: map[string]any{"v": shape.v, "w": 1}}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, wantErr := notificationParamsByMap(tc.params)
			got, gotErr := tc.params.MarshalJSON()
			require.Equal(t, wantErr != nil, gotErr != nil, "%v, %v", wantErr, gotErr)
			assert.Equal(t, string(want), string(got))

			notification := JSONRPCNotification{JSONRPC: JSONRPC_VERSION, Method: "notifications/message", Params: tc.params}
			gotWhole, gotErr := json.Marshal(notification)
			require.Equal(t, wantErr != nil, gotErr != nil, "inside a notification: %v, %v", wantErr, gotErr)
			if wantErr == nil {
				wantWhole := `{"jsonrpc":"2.0","method":"notifications/message","params":` + string(want) + `}`
				if tc.params.Meta == nil && tc.params.AdditionalFields == nil {
					wantWhole = `{"jsonrpc":"2.0","method":"notifications/message"}`
				}
				assert.Equal(t, wantWhole, string(gotWhole))
			}
		})
	}
}

// Params with no _meta to add or drop are encoded from their own fields:
// the map MarshalJSON gathered them into made 2 allocations more.
func TestNotificationParamsMarshalAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	params := NotificationParams{AdditionalFields: map[string]any{"progressToken": "p-1", "progress": 1, "total": 2}}
	allocs := testing.AllocsPerRun(1000, func() { _, _ = params.MarshalJSON() })
	assert.LessOrEqual(t, allocs, 12.0, "allocations per notification params encoded")
}
