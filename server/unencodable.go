package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/pbednarcik/flexmcp/mcp"
)

// errNotEncoded marks a message that could not be encoded, such as a tool
// result holding NaN: nothing of it was written, so the transport is as good
// as before. A response is answered with [answerInPlaceOf] instead; any
// other message is dropped. Either way the cause goes to the server's log.
var errNotEncoded = errors.New("message cannot be encoded")

// notEncoded wraps the encoding's error in errNotEncoded.
func notEncoded(err error) error {
	return fmt.Errorf("%w: %w", errNotEncoded, err)
}

// answerInPlaceOf returns the internal error that answers the request
// message answered, when message, a response, could not be encoded: the
// client is not left waiting, and is told no more than a recovered panic
// tells it. A message that answers no request has no stand-in.
func answerInPlaceOf(message any) (mcp.JSONRPCMessage, bool) {
	var id mcp.RequestId
	switch m := message.(type) {
	case mcp.JSONRPCResponse:
		id = m.ID
	case mcp.JSONRPCError:
		id = m.ID
	default:
		return nil, false
	}
	return mcp.JSONRPCError{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      id,
		Error:   mcp.NewJSONRPCErrorDetails(mcp.INTERNAL_ERROR, internalErrorMessage, nil),
	}, true
}

// encodeWriter encodes one message at a time, as json.Encoder does: the
// whole message, newline included, in one write, made only once it is
// encoded. So an Encode error with no write is the encoding's, and nothing of
// the message reached the writer. A transport keeps one, so that encoding
// through it costs nothing more than json.NewEncoder(w).Encode.
type encodeWriter struct {
	w      io.Writer
	header statusWriter // sent status before the first write; nil for none
	status int
	wrote  bool
	// prefix goes out in a write of its own before the message's first
	// bytes: an SSE event's field.
	prefix []byte
	// response is the response being encoded, held here so that the encoder
	// is handed a pointer: a message handed over by value is copied to the
	// heap to be addressed, an allocation each.
	response mcp.JSONRPCResponse
}

// addressed is message as the encoder is best handed it: a response as a
// pointer to the writer's own copy, let go once it is written; any other
// message as it is.
func (e *encodeWriter) addressed(message any) any {
	if m, ok := message.(mcp.JSONRPCResponse); ok {
		e.response = m
		return &e.response
	}
	return message
}

// statusWriter sends an HTTP status.
type statusWriter interface{ WriteHeader(statusCode int) }

// encode writes message to w. With header, status is sent first, and only
// with the message's bytes: a message that cannot be encoded leaves the
// status to the stand-in that answers in its place. A message that cannot
// be encoded answers an error wrapping errNotEncoded, and writes nothing.
func (e *encodeWriter) encode(w io.Writer, header statusWriter, status int, message any) error {
	e.w, e.header, e.status, e.wrote, e.prefix = w, header, status, false, nil
	defer func() { e.w, e.header, e.response = nil, nil, mcp.JSONRPCResponse{} }()
	err := json.NewEncoder(e).Encode(e.addressed(message))
	if err != nil && !e.wrote {
		return notEncoded(err)
	}
	return err
}

func (e *encodeWriter) Write(p []byte) (int, error) {
	if !e.wrote {
		if e.header != nil {
			e.header.WriteHeader(e.status)
		}
		e.wrote = true
		if len(e.prefix) > 0 {
			if _, err := e.w.Write(e.prefix); err != nil {
				return 0, err
			}
		}
	}
	return e.w.Write(p)
}

// event writes message to w as one SSE event, encoded straight into the
// writes rather than into a copy of its own: the event field, the message
// with the newline the encoder ends it with, then the newline that ends the
// event. A message that cannot be encoded writes nothing and answers an error
// wrapping errNotEncoded.
func (e *encodeWriter) event(w io.Writer, message any) error {
	e.w, e.header, e.wrote, e.prefix = w, nil, false, sseEventData
	defer func() { e.w, e.prefix, e.response = nil, nil, mcp.JSONRPCResponse{} }()
	err := json.NewEncoder(e).Encode(e.addressed(message))
	if err == nil {
		_, err = w.Write(sseEventEnd[1:])
	}
	switch {
	case err == nil:
		return nil
	case !e.wrote:
		return notEncoded(err)
	}
	return fmt.Errorf("failed to write SSE event: %w", err)
}
