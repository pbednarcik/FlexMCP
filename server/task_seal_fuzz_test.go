package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"sync"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
)

// fuzzSealHandlerIDs are the handler ids the seeds are minted for.
var fuzzSealHandlerIDs = []string{"", "job-7", "j", string(make([]byte, taskIDMaxHandlerLen))}

type fuzzMinted struct{ id, caller string }

// fuzzSealCaller is the context key of the caller WithTaskCaller reports.
type fuzzSealCaller struct{}

// fuzzSealFixture is one sealer, one server holding it, and the ids minted
// for the seeds, for every input of a fuzz worker.
var fuzzSealFixture = sync.OnceValues(func() (*MCPServer, map[fuzzMinted]string) {
	srv := NewMCPServer("tasks", "1.0.0", WithToolCapabilities(true), WithTaskHandler(newFakeTasks()),
		WithTaskCaller(func(ctx context.Context) string {
			caller, _ := ctx.Value(fuzzSealCaller{}).(string)
			return caller
		}))
	srv.taskSealer = testTaskSealer(1, "svc-a")
	// seal draws a random nonce, so each fuzz worker, a process of its own,
	// would mint other ids than the seeds the coordinator minted; the ids are
	// minted here with fixed nonces in the layout seal writes, and
	// TestFuzzTaskSealerMintsAsSeal holds them to it.
	minted := make(map[fuzzMinted]string)
	for i, handlerID := range fuzzSealHandlerIDs {
		for j, caller := range []string{"", "alice", "Alice"} {
			minted[fuzzMinted{fuzzMint(srv.taskSealer, handlerID, caller, byte(3*i+j)), caller}] = handlerID
		}
	}
	return srv, minted
})

// fuzzMint is seal with the nonce filled with nonce.
func fuzzMint(s *taskSealer, handlerID, caller string, nonce byte) string {
	raw := []byte{taskIDVersion}
	raw = append(raw, bytes.Repeat([]byte{nonce}, taskIDNonceLen)...)
	raw = append(raw, s.epoch[:]...)
	raw = binary.AppendUvarint(raw, uint64(len(handlerID)))
	raw = append(raw, handlerID...)
	mac := s.mac(raw, caller)
	return base64.RawURLEncoding.EncodeToString(append(raw, mac[:taskIDMACLen]...))
}

// The fuzzer's fixed-nonce ids are ids seal could have minted: the same
// length, the same bytes but the nonce, and they open.
func TestFuzzTaskSealerMintsAsSeal(t *testing.T) {
	s := testTaskSealer(1, "svc-a")
	for _, handlerID := range fuzzSealHandlerIDs {
		sealed, err := s.seal(handlerID, "alice")
		if err != nil {
			t.Fatal(err)
		}
		minted := fuzzMint(s, handlerID, "alice", 9)
		a, _ := base64.RawURLEncoding.DecodeString(sealed)
		b, _ := base64.RawURLEncoding.DecodeString(minted)
		if len(a) != len(b) || !bytes.Equal(a[:1], b[:1]) || !bytes.Equal(a[taskIDEpochOff:len(a)-taskIDMACLen], b[taskIDEpochOff:len(b)-taskIDMACLen]) {
			t.Fatalf("given handler %q, the fuzzer mints %x where seal mints %x", handlerID, b, a)
		}
		if got, err := s.open(minted, "alice"); err != nil || got != handlerID {
			t.Fatalf("given handler %q, the fuzzer's id opens to %q, %v", handlerID, got, err)
		}
	}
}

// FuzzTaskSealerOpen opens arbitrary ids for arbitrary callers. What the
// sealer's contract says, checked without its code:
//   - only an id minted for that caller opens, to the handler id it was minted
//     for: no other spelling, caller or forged id opens (an HMAC forgery is out
//     of a fuzzer's reach, so any other open is a fault);
//   - every refusal is errTaskUnknown or errTaskGone, with no handler id, and
//     "gone" only for an id spelled as minted whose epoch is not this
//     server's;
//   - never a panic.
//
// The id also goes to tasks/get through HandleMessage, where every refusal is
// one of two answers, byte for byte but for the id: -32602 with
// {"reason":"unknown"} or {"reason":"gone"}, the reason the sealer gave, and
// nothing of the id in it.
func FuzzTaskSealerOpen(f *testing.F) {
	_, minted := fuzzSealFixture()
	for m := range minted {
		f.Add(m.id, m.caller)
		f.Add(m.id, m.caller+"\x00")
		f.Add(m.id+"A", m.caller)
		f.Add(m.id[:len(m.id)-1], m.caller)
		f.Add("\n"+m.id, m.caller)
	}
	// alice's id for a caller of the same length, which only the caller's
	// bytes in the MAC tell apart.
	for m := range minted {
		if m.caller == "alice" {
			f.Add(m.id, "Alice")
		}
	}
	other, _ := newTaskSealer(nil, "svc-a").seal("job-7", "alice")
	f.Add(other, "alice")
	f.Add(other+"\n", "alice")
	f.Add("", "")
	f.Add("not-a-task", "alice")
	f.Fuzz(func(t *testing.T, id, caller string) {
		srv, minted := fuzzSealFixture()
		s := srv.taskSealer
		handlerID, err := s.open(id, caller)
		want, isMinted := minted[fuzzMinted{id, caller}]
		if isMinted {
			if err != nil || handlerID != want {
				t.Fatalf("given an id minted for caller %q and handler %q, open gives %q, %v", caller, want, handlerID, err)
			}
			return
		}
		if err == nil {
			t.Fatalf("given id %q for caller %q, minted for no such pair, open opened it to handler %q", id, caller, handlerID)
		}
		if handlerID != "" {
			t.Fatalf("given id %q refused (%v), open still gives handler %q", id, err, handlerID)
		}
		reason := ""
		// The very sentinel is the contract, so errors.Is is not used.
		switch err {
		case errTaskUnknown: //nolint:errorlint // the sentinel itself
			reason = "unknown"
		case errTaskGone: //nolint:errorlint // the sentinel itself
			reason = "gone"
			raw, decErr := base64.RawURLEncoding.Strict().DecodeString(id)
			if decErr != nil || base64.RawURLEncoding.EncodeToString(raw) != id || len(id) > taskIDMaxLen ||
				len(raw) < taskIDFixedLen || bytes.Equal(raw[taskIDEpochOff:taskIDLenOff], s.epoch[:]) {
				t.Fatalf("given id %q, open says gone, but it is not an id spelled as minted with another epoch", id)
			}
		default:
			t.Fatalf("given id %q, open refuses with %v, neither unknown nor gone", id, err)
		}

		// Over the wire, as a client sends it: JSON carries the id as a
		// string, so one that is no valid UTF-8 reaches the server changed.
		wireID := id
		if quoted, qErr := json.Marshal(id); qErr == nil {
			_ = json.Unmarshal(quoted, &wireID)
		}
		if _, sent := minted[fuzzMinted{wireID, caller}]; sent {
			return
		}
		if _, wireErr := s.open(wireID, caller); wireErr == nil {
			t.Fatalf("given id %q as sent on the wire, %q opens", id, wireID)
		} else if wireErr == errTaskGone { //nolint:errorlint // the very value is the contract
			reason = "gone"
		} else {
			reason = "unknown"
		}
		params := map[string]any{"taskId": wireID, "_meta": map[string]any{
			mcp.MetaKeyProtocolVersion:    mcp.ProtocolVersion20260728,
			mcp.MetaKeyClientInfo:         map[string]any{"name": "c", "version": "1"},
			mcp.MetaKeyClientCapabilities: declaringTasks(),
		}}
		body, mErr := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": mcp.MethodTasksGet, "params": params})
		if mErr != nil {
			t.Fatal(mErr)
		}
		ctx := context.WithValue(t.Context(), fuzzSealCaller{}, caller)
		out, mErr := json.Marshal(srv.HandleMessage(ctx, body))
		if mErr != nil {
			t.Fatal(mErr)
		}
		wantOut := map[string]string{
			"unknown": `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown: no such task","data":{"reason":"unknown"}}}`,
			"gone":    `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"gone: the task ended or the server restarted; call the tool again","data":{"reason":"gone"}}}`,
		}[reason]
		if string(out) != wantOut {
			t.Fatalf("given task id %q for caller %q, tasks/get answers\n %s\nwant the one %s answer\n %s", wireID, caller, out, reason, wantOut)
		}
	})
}
