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
