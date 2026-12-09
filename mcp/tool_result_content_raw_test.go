package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tool result's structured content as read is marshaled in place of
// StructuredContent only while it reads, strictly, as that value: a name given
// twice, or a string that is not UTF-8, is marshaled as decoded, the one value
// a reader of StructuredContent saw.
func TestToolResultContentMarshalsItsRawStructuredContentOnlyWhenItReadsStrictly(t *testing.T) {
	tests := []struct {
		name, structured, want string
	}{
		{"an exact number", `{"recordId":9007199254740993}`, `{"recordId":9007199254740993}`},
		{"a name given twice", `{"secret":"s3cr3t","secret":"harmless"}`, `{"secret":"harmless"}`},
		{"a name given twice, nested", `{"rows":[{"k":1,"k":2}]}`, `{"rows":[{"k":2}]}`},
		{"a string that is not UTF-8", "{\"s\":\"a\xffb\"}", "{\"s\":\"a�b\"}"},
		{"an escaped lone surrogate", `{"s":"a\ud800b"}`, "{\"s\":\"a�b\"}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var block ToolResultContent
			require.NoError(t, json.Unmarshal([]byte(`{"type":"tool_result","toolUseId":"call","content":[],"structuredContent":`+tt.structured+`}`), &block))
			encoded, err := json.Marshal(block)
			require.NoError(t, err)
			var out struct {
				StructuredContent json.RawMessage `json:"structuredContent"`
			}
			require.NoError(t, json.Unmarshal(encoded, &out), "%q", encoded)
			assert.Equal(t, tt.want, string(out.StructuredContent), "%q", encoded)
		})
	}
}

// RawStructuredContent goes out only beside a StructuredContent it decodes
// to: a value that sets the bytes alone, or a read value whose
// StructuredContent is cleared, writes no structuredContent member, and
// bytes that go out are compacted, their literals as written.
func TestToolResultContentWritesRawStructuredContentOnlyBesideItsValue(t *testing.T) {
	member := func(t *testing.T, block ToolResultContent) (string, bool) {
		t.Helper()
		encoded, err := json.Marshal(block)
		require.NoError(t, err)
		var out map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(encoded, &out), "%q", encoded)
		got, present := out["structuredContent"]
		return string(got), present
	}
	read := func(t *testing.T, structured string) ToolResultContent {
		t.Helper()
		var block ToolResultContent
		require.NoError(t, json.Unmarshal([]byte(`{"type":"tool_result","toolUseId":"u","content":[],"structuredContent":`+structured+`}`), &block))
		return block
	}

	for _, tt := range []struct{ name, structured, want string }{
		{"an exact number", `{"id":9007199254740993}`, `{"id":9007199254740993}`},
		{"compacted, literals kept", ` { "b" : 1 , "a" : [ 1.50 ] } `, `{"b":1,"a":[1.50]}`},
		{"null", `null`, `null`},
	} {
		t.Run("read: "+tt.name, func(t *testing.T) {
			got, present := member(t, read(t, tt.structured))
			require.True(t, present)
			assert.Equal(t, tt.want, got)
		})
	}

	for _, raw := range []string{`{"id":9007199254740993}`, `{"id":1,"id":2}`, "{\"s\":\"a\xffb\"}"} {
		t.Run("raw alone: "+raw, func(t *testing.T) {
			_, present := member(t, ToolResultContent{Type: "tool_result", ToolUseID: "u", Content: []Content{}, RawStructuredContent: json.RawMessage(raw)})
			assert.False(t, present)
		})
	}

	t.Run("read, then cleared", func(t *testing.T) {
		block := read(t, `{"recordId":9007199254740993,"secret":"s3cr3t"}`)
		block.StructuredContent = nil
		_, present := member(t, block)
		assert.False(t, present)
	})
}

// Bytes in RawStructuredContent that are not JSON fail the marshal, whether
// StructuredContent is set beside them or not, rather than go out or be
// dropped unseen.
func TestToolResultContentRefusesRawStructuredContentThatIsNotJSON(t *testing.T) {
	for _, raw := range []string{`{"id":`, `   `, `{"id":1}x`, `nul`} {
		for _, structured := range []any{nil, map[string]any{"id": float64(1)}} {
			block := ToolResultContent{Type: "tool_result", ToolUseID: "u", Content: []Content{}, StructuredContent: structured, RawStructuredContent: json.RawMessage(raw)}
			encoded, err := json.Marshal(block)
			assert.ErrorContains(t, err, "structured content", "raw %q beside %v: %s", raw, structured, encoded)
		}
	}
}
