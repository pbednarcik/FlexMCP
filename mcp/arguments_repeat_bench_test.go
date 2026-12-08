package mcp

import (
	"encoding/json"
	"testing"
)

// BenchmarkBindArgumentsManyNames binds arguments of 200 members into a
// struct: those of a call decoded at once, and the same bytes set in process,
// which no decode read.
func BenchmarkBindArgumentsManyNames(b *testing.B) {
	var target struct {
		N0   int `json:"n0"`
		N199 int `json:"n199"`
	}
	data := []byte(manyNames(200, false))
	var decoded CallToolRequest
	if err := json.Unmarshal([]byte(`{"name":"t","arguments":`+string(data)+`}`), &decoded.Params); err != nil {
		b.Fatal(err)
	}
	inProcess := CallToolRequest{Params: CallToolParams{RawArguments: data}}
	for _, leg := range []struct {
		name string
		r    CallToolRequest
	}{{"decoded", decoded}, {"inprocess", inProcess}} {
		b.Run(leg.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := leg.r.BindArguments(&target); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
