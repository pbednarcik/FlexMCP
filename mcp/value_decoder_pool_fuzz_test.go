package mcp

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// fuzzDecodeWith decodes data with d, as a _meta or as a tool call's
// arguments.
func fuzzDecodeWith(d *valueDecoder, data []byte, asMeta bool) (any, bool) {
	if asMeta {
		var m Meta
		if !d.decodeMeta(&m, data) {
			return nil, false
		}
		return m, true
	}
	return d.decodeArguments(data)
}

// FuzzPooledDecoderReuse holds that a value decoder kept between messages
// carries nothing of one message into the next: decoding b after a on one
// decoder gives what a fresh decoder gives for b, a's value is not changed by
// the caller reusing a's bytes nor by the decodes after it, and the decoder
// keeps none of the input once done (it holds no caller's bytes alive, and an
// escape buffer of at most maxKeptUnquoted). Where the fresh decode settles
// b as a tool call's arguments, encoding/json reads b the same, with
// UseNumber for a decoder that keeps numbers. mode picks, bit by bit, a or b
// as a _meta, and the decoder keeping numbers.
func FuzzPooledDecoderReuse(f *testing.F) {
	many := make([]string, 0, maxKeptStrings+10)
	for i := range maxKeptStrings + 10 {
		many = append(many, strconv.Quote("k"+strconv.Itoa(i))+":"+strconv.Quote("v"+strconv.Itoa(i)))
	}
	manyStrings := "{" + strings.Join(many, ",") + "}"
	longEscape := `{"s":"` + strings.Repeat(`\n`, maxKeptUnquoted) + `"}`
	for _, seed := range []struct {
		a, b string
		mode byte
	}{
		{`{"progressToken":"t1","a":"secret-of-a"}`, `{"progressToken":"t2","b":"x"}`, 3},
		{`{"a":"secret-of-a","n":1}`, `{"secret-of-a":"secret-of-a"}`, 0},
		{`{"a":"escAped"}`, `{"a":"escAped"}`, 0},
		{`{"a":"x","b":[1,2,{"c":`, `{"c":3}`, 0},
		{`{"k":"v"`, `{"k":"v"}`, 1},
		{manyStrings, `{"k3":"v3","k300":"v300"}`, 0},
		{longEscape, `{"s":"\n"}`, 0},
		{`{"n":12345678901234567890}`, `{"n":1.5e3}`, 4},
		{`{"n":1e400}`, `{"n":1}`, 4},
		{`{"a":"\ud800"}`, "{\"a\":\"\xff\"}", 0},
		{`{"a":1,"a":2}`, `{"a":1,"a":2}`, 2},
		{`[1,"a",null,true]`, `["a",{"a":"a"}]`, 0},
	} {
		f.Add([]byte(seed.a), []byte(seed.b), seed.mode)
	}
	f.Fuzz(func(t *testing.T, a, b []byte, mode byte) {
		aMeta, bMeta, numbers := mode&1 != 0, mode&2 != 0, mode&4 != 0
		if len(a) > maxFastInput || len(b) > maxFastInput {
			t.Skip("past maxFastInput the pool is not used")
		}
		fresh := func() *valueDecoder {
			d := newValueDecoder().(*valueDecoder)
			d.numbers = numbers
			return d
		}
		aCopy := bytes.Clone(a)
		wantA, wantAOK := fuzzDecodeWith(fresh(), aCopy, aMeta)
		wantB, wantBOK := fuzzDecodeWith(fresh(), bytes.Clone(b), bMeta)

		d := fresh()
		// The engine's bytes are not to be written: a is decoded from a
		// buffer of its own, which the caller then reuses.
		aBuf := bytes.Clone(a)
		gotA, gotAOK := fuzzDecodeWith(d, aBuf, aMeta)
		if gotAOK != wantAOK || !reflect.DeepEqual(gotA, wantA) {
			t.Fatalf("given a %q, two fresh decoders disagree: %v %#v and %v %#v", aCopy, gotAOK, gotA, wantAOK, wantA)
		}
		// The caller reuses a's buffer, as a transport's read loop does.
		for i := range aBuf {
			aBuf[i] = 'x'
		}
		gotB, gotBOK := fuzzDecodeWith(d, b, bMeta)
		if gotBOK != wantBOK || !reflect.DeepEqual(gotB, wantB) {
			t.Fatalf("given b %q decoded after a %q (mode %d), the reused decoder gives %v %#v, a fresh one %v %#v",
				b, aCopy, mode, gotBOK, gotB, wantBOK, wantB)
		}
		if !reflect.DeepEqual(gotA, wantA) {
			t.Fatalf("given a %q, its value changed once a's bytes were reused and b %q decoded: now %#v, want %#v", aCopy, b, gotA, wantA)
		}
		againA, againAOK := fuzzDecodeWith(d, aCopy, aMeta)
		if againAOK != wantAOK || !reflect.DeepEqual(againA, wantA) {
			t.Fatalf("given a %q decoded again after b %q, got %v %#v, want %v %#v", aCopy, b, againAOK, againA, wantAOK, wantA)
		}
		if d.in.Cap() != 0 || d.in.Len() != 0 {
			t.Fatalf("given a %q and b %q, the decoder still holds an input of cap %d once done", aCopy, b, d.in.Cap())
		}
		if cap(d.unq) > maxKeptUnquoted {
			t.Fatalf("given a %q and b %q, the decoder keeps an escape buffer of %d bytes, past %d", aCopy, b, cap(d.unq), maxKeptUnquoted)
		}
		if len(d.strs) > maxKeptStrings {
			t.Fatalf("the decoder keeps %d strings, past %d", len(d.strs), maxKeptStrings)
		}
		if wantBOK && !bMeta {
			var ref any
			dec := json.NewDecoder(bytes.NewReader(b))
			if numbers {
				dec.UseNumber()
			}
			if err := dec.Decode(&ref); err != nil {
				t.Fatalf("given b %q, the fast decoder settles it but encoding/json does not (%v)", b, err)
			}
			if !reflect.DeepEqual(ref, wantB) {
				t.Fatalf("given b %q, the fast decoder gives %#v, encoding/json %#v", b, wantB, ref)
			}
		}
	})
}
