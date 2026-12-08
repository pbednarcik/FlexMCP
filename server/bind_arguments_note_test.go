package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// noteArgs is what noteTool's typed handler binds: a member a client may
// send twice, whose two objects merge when bound from the bytes.
type noteArgs struct {
	Meta struct {
		Location string `json:"location"`
		Other    string `json:"other"`
	} `json:"meta"`
}

// Arguments of one length, the first naming meta once, the second twice:
// bound as decoded, the second gives location "" and other "b", merged it
// gives "a" and "b".
const (
	noteUnique   = `{"meta":{"location":"a"},"mexa":{"other":"b"}}`
	noteRepeated = `{"meta":{"location":"a"},"meta":{"other":"b"}}`
)

// noteTool is "t", whose typed handler answers what it bound as
// location/other, its handler first giving it noteRepeated: copied over the
// arguments when own is "copy", in their place when it is "replace".
func noteTool(onDemand bool, own string) ServerTool {
	typed := mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a noteArgs) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(fmt.Sprintf("%s/%s", a.Meta.Location, a.Meta.Other)), nil
	})
	return ServerTool{
		Tool: mcp.NewToolWithRawSchema("t", "", json.RawMessage(`{"type":"object"}`)),
		Handler: func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			switch own {
			case "copy":
				copy(r.Params.RawArguments, noteRepeated)
			case "replace":
				r.Params.RawArguments = json.RawMessage(noteRepeated)
			}
			return typed(ctx, r)
		},
		ArgumentsOnDemand: onDemand,
	}
}

// What the decode of the bytes sent noted of a member named twice is read
// for those bytes alone: bytes a hook or a middleware rewrote where they lie,
// or set in their place, and bytes the tool's own handler wrote or set, are
// scanned, and their repeated member binds as decoded, the last whole, at
// once as on demand. Mutants they catch: the note read once the sum of the
// bytes sent no longer matches, or with no sum taken at the decode; the note
// read for bytes other than those sent (a/b, the merge).
func TestBindArgumentsDecodeNoteHoldsForTheBytesSentAlone(t *testing.T) {
	for _, tc := range []struct {
		by, how string
	}{
		{"client", "sends"},
		{"hook", "copy"},
		{"hook", "replace"},
		{"middleware", "copy"},
		{"middleware", "replace"},
		{"handler", "copy"},
		{"handler", "replace"},
	} {
		for _, onDemand := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/onDemand=%v", tc.by, tc.how, onDemand), func(t *testing.T) {
				rewrite := func(r *mcp.CallToolRequest) {
					if tc.how == "copy" {
						copy(r.Params.RawArguments, noteRepeated)
						return
					}
					r.Params.RawArguments = json.RawMessage(noteRepeated)
				}
				opts := []ServerOption{WithToolCapabilities(false)}
				switch tc.by {
				case "hook":
					hooks := &Hooks{}
					hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) { rewrite(r) })
					opts = append(opts, WithHooks(hooks))
				case "middleware":
					opts = append(opts, WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
						return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							rewrite(&r)
							return next(ctx, r)
						}
					}))
				}
				sent := noteUnique
				if tc.by == "client" {
					sent = noteRepeated
				}
				require.Equal(t, len(noteUnique), len(noteRepeated))
				srv := NewMCPServer("test", "1.0.0", opts...)
				own := ""
				if tc.by == "handler" {
					own = tc.how
				}
				srv.AddTools(noteTool(onDemand, own))
				assert.Equal(t, "/b", bindCall(t, srv, sent, false))
			})
		}
	}
}

// A hook's bytes that name a member twice bind their numbers exact, whatever
// the decode of the bytes sent noted: bytes rewritten where they lie, and
// bytes set in params the hook decoded itself with no arguments. Mutants it catches: the note of the bytes sent, or of
// the hook's own decode, kept for the hook's bytes, so that the map is bound
// (9007199254740996, the id as a float64).
func TestBindArgumentsHookBytesNamedTwiceKeepNumbersExact(t *testing.T) {
	const sent = `{"id":9007199254740995,"z":0,"y":0}`
	const repeated = `{"id":9007199254740995,"z":0,"z":0}`
	require.Equal(t, len(sent), len(repeated))
	for _, how := range []string{"copy", "own decode"} {
		for _, onDemand := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/onDemand=%v", how, onDemand), func(t *testing.T) {
				hooks := &Hooks{}
				hooks.AddBeforeCallTool(func(_ context.Context, _ any, r *mcp.CallToolRequest) {
					if how == "copy" {
						copy(r.Params.RawArguments, repeated)
						return
					}
					require.NoError(t, json.Unmarshal([]byte(`{"name":"t","arguments":null}`), &r.Params))
					r.Params.RawArguments = json.RawMessage(repeated)
				})
				srv := NewMCPServer("test", "1.0.0", WithToolCapabilities(false), WithHooks(hooks))
				srv.AddTools(bigTool(onDemand))
				assert.Equal(t, "9007199254740995/0", bindCall(t, srv, sent, false))
			})
		}
	}
}

// ownDecodeArgs is what ownDecodeTool's typed handler binds.
type ownDecodeArgs struct {
	X    string `json:"x"`
	Meta struct {
		Location string `json:"location"`
		Other    string `json:"other"`
	} `json:"meta"`
}

// ownDecodeTool is "t", whose schema admits meta.location only empty, with a
// typed handler that answers what it bound as location/other.
func ownDecodeTool(onDemand bool) ServerTool {
	return ServerTool{
		Tool: mcp.NewToolWithRawSchema("t", "", json.RawMessage(`{"type":"object","properties":{"meta":{"type":"object","properties":{"location":{"type":"string","maxLength":0}}}}}`)),
		Handler: mcp.NewTypedToolHandler(func(_ context.Context, _ mcp.CallToolRequest, a ownDecodeArgs) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(fmt.Sprintf("%s/%s", a.Meta.Location, a.Meta.Other)), nil
		}),
		ArgumentsOnDemand: onDemand,
	}
}

// A middleware that decodes params of its own, then copies over their bytes
// ones that name meta twice and decode to the same map, has those bytes bound
// as decoded, the last meta whole: the note its decode took holds for the
// bytes that decode read alone, not for the ones written where they lay,
// though their sum was taken again when the request reached the chain's end.
// With input validation outside the middlewares and inside, at once and on
// demand. Mutant it catches: the note trusted for bytes whose sum was taken
// after the decode (a/b, the merge).
func TestBindArgumentsMiddlewareOwnDecodeRewrittenInPlace(t *testing.T) {
	// written holds invalid UTF-8 in a value, which the comparison cannot
	// read, before a repeated meta; decoded holds U+FFFD there and meta once,
	// padded to written's length: both decode to one map.
	const written = "{\"x\":\"\xff\",\"meta\":{\"location\":\"a\"},\"meta\":{\"other\":\"b\"}}"
	decoded := "{\"x\":\"�\",\"meta\":{\"other\":\"b\"}}"
	decoded = decoded[:len(decoded)-1] + strings.Repeat(" ", len(written)-len(decoded)) + "}"
	require.Equal(t, len(written), len(decoded))
	for _, inside := range []bool{false, true} {
		for _, onDemand := range []bool{false, true} {
			t.Run(fmt.Sprintf("inside=%v/onDemand=%v", inside, onDemand), func(t *testing.T) {
				opts := []ServerOption{WithToolCapabilities(false), WithInputSchemaValidation(), WithToolHandlerMiddleware(func(next ToolHandlerFunc) ToolHandlerFunc {
					return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						var own mcp.CallToolParams
						require.NoError(t, json.Unmarshal([]byte(`{"name":"t","arguments":`+decoded+`}`), &own))
						copy(own.RawArguments, written)
						r.Params = own
						return next(ctx, r)
					}
				})}
				if inside {
					opts = append(opts, WithInputValidationInsideMiddleware())
				}
				srv := NewMCPServer("test", "1.0.0", opts...)
				srv.AddTools(ownDecodeTool(onDemand))
				assert.Equal(t, "/b", bindCall(t, srv, `{"x":"y"}`, false))
			})
		}
	}
}
