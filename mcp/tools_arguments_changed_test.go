package mcp

import (
	"encoding/json"
	"testing"

	"github.com/pbednarcik/flexmcp/internal/argsdecode"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// exposedCall decodes params as a server decodes a call's, and marks it as
// one a hook or middleware sees.
func exposedCall(t *testing.T, params string) CallToolRequest {
	t.Helper()
	var r CallToolRequest
	require.NoError(t, json.Unmarshal([]byte(params), &r.Params))
	argsdecode.MarkExposed(&r.Params)
	return r
}

// A changed map that cannot be encoded is an error of the bind, and a cycle
// ends: the comparison follows what was sent. Mutant it catches: a
// comparison driven by the map (it does not return).
func TestBindArgumentsChangedUnencodable(t *testing.T) {
	var target struct {
		A any `json:"a"`
	}
	r := exposedCall(t, `{"name":"t","arguments":{"a":{"a":1}}}`)
	cycle := r.GetArguments()
	cycle["a"] = cycle
	assert.Error(t, r.BindArguments(&target), "a cycle")

	r = exposedCall(t, `{"name":"t","arguments":{"a":1}}`)
	r.GetArguments()["a"] = make(chan int)
	assert.ErrorContains(t, r.BindArguments(&target), "failed to marshal arguments")
}

// Telling a changed map from the bytes sent allocates nothing: a difference
// the walk found is not decoded for. Mutant it catches: every false of the
// walk settled by a decode.
func TestChangedArgumentsAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	r := exposedCall(t, `{"name":"t","arguments":{"a":1,"b":{"c":[1,2,3]}}}`)
	r.GetArguments()["a"] = 2.0
	_, changed := r.Params.changedArguments()
	require.True(t, changed)
	assert.Zero(t, testing.AllocsPerRun(100, func() { r.Params.changedArguments() }))
}

// A request decoded again forgets the bytes the first decode read: bytes a
// middleware then sets are bound as they are. Mutant it catches: sent not
// reset by a decode.
func TestBindArgumentsDecodedAgainForgetsTheSentBytes(t *testing.T) {
	r := exposedCall(t, `{"name":"t","arguments":{"a":1}}`)
	require.NoError(t, json.Unmarshal([]byte(`{"name":"t"}`), &r.Params))
	argsdecode.MarkExposed(&r.Params)
	r.Params.RawArguments = json.RawMessage(`{"a":5}`)
	var target struct {
		A int `json:"a"`
	}
	require.NoError(t, r.BindArguments(&target))
	assert.Equal(t, 5, target.A)
}

// A call no one marked as seen binds what was sent, whatever its map holds:
// in process, RawArguments are bound as they are. Mutant it catches: the
// comparison run on a call no hook or middleware sees.
func TestBindArgumentsUnexposedBindsWhatWasSent(t *testing.T) {
	var r CallToolRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"t","arguments":{"a":1}}`), &r.Params))
	r.GetArguments()["a"] = 2.0
	var target struct {
		A int `json:"a"`
	}
	require.NoError(t, r.BindArguments(&target))
	assert.Equal(t, 1, target.A)
}

// A request decoded again forgets that it was marked as seen: a map then set
// in process is not compared, and the new bytes are bound. Mutant it
// catches: the mark not reset by a decode.
func TestBindArgumentsDecodedAgainForgetsTheMark(t *testing.T) {
	r := exposedCall(t, `{"name":"t","arguments":{"a":1}}`)
	require.NoError(t, json.Unmarshal([]byte(`{"name":"t","arguments":{"a":5}}`), &r.Params))
	r.GetArguments()["a"] = 2.0
	var target struct {
		A int `json:"a"`
	}
	require.NoError(t, r.BindArguments(&target))
	assert.Equal(t, 5, target.A)
}

// Binding a seen call of a tool that reads its arguments on demand builds no
// map no getter asked for: nothing built means nothing changed. Mutant it
// catches: the getters' map compared whether a getter built it or not.
func TestBindArgumentsExposedLeavesTheMapUnbuilt(t *testing.T) {
	r, err := decodeOnDemand([]byte(`{"name":"t","arguments":{"a":1}}`))
	require.NoError(t, err)
	argsdecode.MarkExposed(&r.Params)
	var target struct {
		A int `json:"a"`
	}
	require.NoError(t, r.BindArguments(&target))
	assert.Equal(t, 1, target.A)
	require.NotNil(t, r.Params.lazy)
	assert.False(t, r.Params.lazy.built.Load(), "the bind built the getters' map")
}

// Bytes rewritten in RawArguments' own array are bound as they stand, though
// the map still holds what the decode read; telling so allocates nothing,
// and neither does telling that nothing was rewritten. Mutant it catches:
// the sum of the bytes sent not compared (the map is bound: 1).
func TestBindArgumentsBytesRewrittenWhereTheyLie(t *testing.T) {
	r := exposedCall(t, `{"name":"t","arguments":{"a":1}}`)
	copy(r.Params.RawArguments, `{"a":7}`)
	var target struct {
		A int `json:"a"`
	}
	require.NoError(t, r.BindArguments(&target))
	assert.Equal(t, 7, target.A)
	if raceEnabled {
		return
	}
	assert.Zero(t, testing.AllocsPerRun(100, func() { r.Params.changedArguments() }))
	untouched := exposedCall(t, `{"name":"t","arguments":{"a":1}}`)
	assert.Zero(t, testing.AllocsPerRun(100, func() { untouched.Params.changedArguments() }))
}

// Marking a call as seen, which sums the bytes sent, allocates nothing.
func TestMarkExposedAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	var r CallToolRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"t","arguments":{"a":1,"b":{"c":[1,2,3]}}}`), &r.Params))
	assert.Zero(t, testing.AllocsPerRun(100, func() { argsdecode.MarkExposed(&r.Params) }))
}
