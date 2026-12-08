package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/internal/argsdecode"
)

// onDemandCall decodes params as a server decodes the call of a tool that
// reads its arguments on demand, and marks it as one a hook or middleware
// sees.
func onDemandCall(t *testing.T, params string) CallToolRequest {
	t.Helper()
	var r CallToolRequest
	argsdecode.SetOnDemand(&r.Params, func(string) bool { return true })
	require.NoError(t, json.Unmarshal([]byte(params), &r.Params))
	argsdecode.SetOnDemand(&r.Params, nil)
	argsdecode.MarkExposed(&r.Params)
	return r
}

// bindsSent answers true for a marked call whose RawArguments are the bytes
// its map, built or left to the getters, was decoded from, unwritten and
// decoding, a hook's that FollowBytes took too, and false for every other:
// input validation judges the bytes as written only where BindArguments
// binds them so. Mutants it catches: each guard of bindsSent dropped (a
// request decoded again keeps the sum of its first decode, so the mark's
// guard is its own).
func TestBindsSent(t *testing.T) {
	const params = `{"name":"t","arguments":{"id":9007199254740993}}`
	for _, tc := range []struct {
		name string
		call func(t *testing.T) CallToolParams
		want bool
	}{
		{"as sent", func(t *testing.T) CallToolParams { return exposedCall(t, params).Params }, true},
		{"as sent, on demand", func(t *testing.T) CallToolParams { return onDemandCall(t, params).Params }, true},
		{"the getters' map read", func(t *testing.T) CallToolParams {
			r := onDemandCall(t, params)
			_ = r.GetArguments()
			return r.Params
		}, true},
		{"a hook's bytes followed", func(t *testing.T) CallToolParams {
			r := exposedCall(t, params)
			r.Params.RawArguments = json.RawMessage(`{"id":9007199254740995}`)
			argsdecode.FollowBytes(&r.Params, nil)
			return r.Params
		}, true},
		{"not marked", func(t *testing.T) CallToolParams {
			var r CallToolRequest
			require.NoError(t, json.Unmarshal([]byte(params), &r.Params))
			return r.Params
		}, false},
		{"decoded again", func(t *testing.T) CallToolParams {
			r := exposedCall(t, params)
			require.NoError(t, json.Unmarshal([]byte(params), &r.Params))
			return r.Params
		}, false},
		{"no arguments sent", func(t *testing.T) CallToolParams { return exposedCall(t, `{"name":"t"}`).Params }, false},
		{"the map changed", func(t *testing.T) CallToolParams {
			r := exposedCall(t, params)
			r.GetArguments()["id"] = 1.0
			return r.Params
		}, false},
		{"the getters' map changed", func(t *testing.T) CallToolParams {
			r := onDemandCall(t, params)
			r.GetArguments()["id"] = 1.0
			return r.Params
		}, false},
		{"new bytes beside the map", func(t *testing.T) CallToolParams {
			r := exposedCall(t, params)
			r.Params.RawArguments = json.RawMessage(`{"id":9007199254740993}`)
			return r.Params
		}, false},
		{"bytes written in place", func(t *testing.T) CallToolParams {
			r := exposedCall(t, params)
			copy(r.Params.RawArguments, `{"id":9007199254740995}`)
			return r.Params
		}, false},
		{"a hook's bytes that do not decode", func(t *testing.T) CallToolParams {
			r := exposedCall(t, params)
			r.Params.RawArguments = json.RawMessage(`{"id":1e400}`)
			argsdecode.FollowBytes(&r.Params, nil)
			return r.Params
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.call(t).bindsSent())
		})
	}
}
