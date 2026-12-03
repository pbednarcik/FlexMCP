package server

import (
	"fmt"
	"testing"
)

// L1: listen L, cancel L, listen L, written back to back on stdio, nothing
// held: the reuse is never refused, holds the stream and receives every list
// change that follows, and it is acknowledged once, besides the cancelled
// listen's acknowledgement if that went out before the cancel was read. A
// request filed for cancellation only once its goroutine runs can miss the
// cancel and refuse the reuse, so this file belongs with the change that
// files stdio requests on the read loop. Its helpers are in
// stdio_listen_reuse_test.go.
func TestStdioServer_AListenReusingACancelledListensIDBackToBackReceivesEveryChange(t *testing.T) {
	h := newListenReuseStdio(t, nil)
	for i := range 50 {
		id := fmt.Sprintf("L%d", i)
		// Given listen, cancel and a reusing listen, written back to back
		h.send(lrListenLine(id) + "\n" + lrCancelLine(id) + "\n" + lrListenLine(id))
		// When the cancelled listen has ended
		h.awaitEnded(t, id, "the cancelled listen, or a refused reuse")
		// Then the reuse holds the stream and receives every change
		h.expectReuseReceives(t, id, fmt.Sprintf("round %d", i))
		// And it was acknowledged once, besides the cancelled listen's
		// acknowledgement if that went out before the cancel was read
		if acks := h.wire.acks[id]; acks < 1 || acks > 2 {
			t.Fatalf("round %d: %d acknowledgements tagged %q, want 1 for the reuse plus at most 1 sent before the cancel", i, acks, id)
		}
		h.endListen(t, id)
	}
}
