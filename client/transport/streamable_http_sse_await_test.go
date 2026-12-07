package transport

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/mcp"
)

// A response the stream queued before the request's context ended, by
// Close or the caller, is the answer: the response arrived. A select
// choosing at random between the two would fail the request about half the
// time.
func TestAResponseQueuedBeforeTheCancelIsTheAnswer(t *testing.T) {
	for range 200 {
		responses := make(chan *JSONRPCResponse, 1)
		queued := &JSONRPCResponse{ID: mcp.NewRequestId(1)}
		responses <- queued
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		response, err := awaitSSEResponse(ctx, responses, &sseStreamEnd{})
		require.NoError(t, err)
		require.Same(t, queued, response)
	}
}

// With nothing queued, the end of the context is the answer; a stream that
// ended without the response answers why it ended.
func TestAwaitSSEResponseWithNothingQueued(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := awaitSSEResponse(ctx, make(chan *JSONRPCResponse, 1), &sseStreamEnd{})
	require.ErrorIs(t, err, context.Canceled)

	closed := make(chan *JSONRPCResponse, 1)
	close(closed)
	_, err = awaitSSEResponse(t.Context(), closed, &sseStreamEnd{failure: assert.AnError})
	require.ErrorIs(t, err, assert.AnError)
}

// A stream whose reader returned because the caller's context ended closes
// its responses with nothing to say why: the end of the context is the
// answer, whichever of the two ready cases the select takes.
func TestAStreamEndedByTheCancelAnswersTheCancel(t *testing.T) {
	for range 200 {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		ended := make(chan *JSONRPCResponse)
		close(ended)

		response, err := awaitSSEResponse(ctx, ended, &sseStreamEnd{})
		require.Nil(t, response)
		require.ErrorIs(t, err, context.Canceled)
	}
}

// endedWithoutDone is a context that has ended but whose Done never fires,
// so that a select on it takes only the other case.
type endedWithoutDone struct{ context.Context }

func (endedWithoutDone) Done() <-chan struct{} { return nil }
func (endedWithoutDone) Err() error            { return context.Canceled }

// A stream that ended for a reason of its own answers that reason, even
// once the context has ended too: a read failure is the request's error, and
// a listening stream that broke off answers nothing.
func TestAStreamsOwnEndAnswersBeforeTheCancel(t *testing.T) {
	for _, tt := range []struct {
		name string
		end  sseStreamEnd
		want error
	}{
		{name: "a read failure", end: sseStreamEnd{failure: assert.AnError}, want: assert.AnError},
		{name: "a listening stream that broke off", end: sseStreamEnd{brokenOff: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ended := make(chan *JSONRPCResponse)
			close(ended)

			response, err := awaitSSEResponse(endedWithoutDone{t.Context()}, ended, &tt.end)
			require.Nil(t, response)
			if tt.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tt.want)
		})
	}
}
