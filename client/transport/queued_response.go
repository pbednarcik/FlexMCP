package transport

import (
	"context"
	"errors"
	"fmt"
)

// queuedResponse takes a response already queued on responses, without
// waiting. A wait for a response that ends for another reason (the caller's
// cancel, Close, a timeout) looks here first: a response that arrived is the
// answer, and a select takes either of two ready cases at random. ok is false
// when none is queued, or when responses is closed.
func queuedResponse(responses <-chan *JSONRPCResponse) (response *JSONRPCResponse, ok bool) {
	select {
	case response, ok = <-responses:
		return response, ok
	default:
		return nil, false
	}
}

// withCtxErr is err, the transport's error for a send it refused or can no
// longer answer, with the end of the send's ctx after it when ctx has ended
// by the time it is read here. A send's ctx is often the one Start was given,
// whose end ends the stream or the child too, so a cancelled send may see the
// transport's end first: it is still ctx.Err() to errors.Is. A cancel that
// lands after the transport decided, and before this read, is added too; the
// caller's own ctx.Err() after the send sees it as well. Legacy SSE adds it
// to its refusals after Close too, though Close does not end ctx. While ctx
// has not ended, err as it is.
func withCtxErr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		return fmt.Errorf("%w: %w", err, ctxErr)
	}
	return err
}
