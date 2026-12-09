package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/pbednarcik/flexmcp/internal/argsdecode"
	"github.com/pbednarcik/flexmcp/mcp"
)

// WithInputValidationInsideMiddleware turns input validation on, as
// WithInputSchemaValidation does, and runs it, and the input validation
// handler, as the innermost link of the tool handler middleware chain: every
// middleware sees a refused call as it sees any other, its refusal as the
// result, its context as the context the handler would have had.
//
// Validation reads the call the chain hands it. A middleware that hands down
// a new map in Params.Arguments, or changes the decoded map in place, has
// the map it left validated, read as a hook before the call has its own,
// whatever numbers the client wrote: one that holds what the bytes decode to
// is judged as those bytes, one that does not as encoded again, each number
// as the float64 it holds, an integer past 2^53 the client wrote included. A
// hook before the call that changes nothing, one that only reads the
// arguments too, leaves the verdict as it is. A typed handler binds the
// arguments a middleware left, new map or changed in place (BindArguments),
// in the request it was handed or in one it built, as it does wherever
// validation runs. Bytes a middleware leaves that BindArguments binds, not
// the map, are validated as written, and the map the getters read beside
// them too: new RawArguments it hands down, bytes it rewrites in place, in
// RawArguments' own array, and a request it builds around new bytes alone.
// When both fail, the input validation handler is asked once, about the
// violations of both, and the default refusal gives the list it is given,
// line for line: a violation both give, once, in the list's order, and a
// line two violations read alike, once. A middleware that clears
// RawArguments of a call to a tool that reads its arguments on demand has
// the arguments sent validated, which the getters still read, and what
// BindArguments binds, none, as an empty object beside them, as validation
// before the middleware judges it. A before-call hook's
// bytes are validated, and its cleared RawArguments leave the arguments sent
// (OnBeforeCallToolFunc). A middleware that answers without calling the rest
// of the chain leaves the call unvalidated, since no handler runs. A fault of
// the input validation handler reaches the middleware as an error, which the
// client gets as an internal error unless a middleware answers it.
//
// The middleware now sees calls whose arguments fail the schema, so one that
// reads Params.Arguments must expect any value there. A task-augmented call
// of the 2025-11-25 protocol version is still validated before its task is
// created, and before the middleware; when a middleware of its chain changed
// what the handler binds or reads since, the call is validated again as the
// chain's innermost link, as a call that is not a task is, and a refusal
// there is the task's result. A call no middleware changed is not, its own
// bytes and map handed down, the same array and the same map, in a request
// rebuilt around them too: a copy of the bytes or the map, or a request a
// middleware decoded itself, given back the call's bytes and map or not, is
// a change, though it holds the same. One a middleware changed is
// validated in two passes, before its task is created and in its chain, and
// the input validation handler is asked once a pass, so twice for such a
// call that fails both. Its order among the options doesn't matter.
func WithInputValidationInsideMiddleware() ServerOption {
	return func(s *MCPServer) {
		s.validateInChain = true
		WithInputSchemaValidation()(s)
	}
}

// validatingHandler returns next behind input validation, for a call of the
// registered tool whose schema registration kept (schema, kept): the request
// the chain hands it is validated and, when it fails, answered as the
// dispatcher answers it without the option, the refusal returned as the
// result and a fault of the input validation handler as the error. Behind a
// user's middleware it runs behind rejoining, so on the request as the
// handler gets it. sentRaw and sentArguments are the call's RawArguments and
// Arguments as the dispatcher held them: a request that still holds both,
// unmarked, which no hook or middleware can have seen, is validated as the
// dispatcher would have validated it; one whose middleware replaced either,
// or that a hook or middleware may have changed in place (marked,
// argsdecode.Call.Exposed), as a round trip of its Arguments, as under a hook
// before the call that changed them, unless the bytes it binds are still the
// ones the map was decoded from (bindsSent): a map holding what was sent, new
// or the call's own, is judged as those bytes. When what BindArguments binds
// is RawArguments other than those (bindsBytes), they are judged as written
// first, and the map after them, so that neither the bind nor the getters
// read what was not judged; when both fail, the input validation handler is
// asked once, about the violations of both. A marked call nothing changed
// pays bindsSent's pass over its bytes and walk of its map, and no encoding;
// that walk falls back to a decode of the bytes when they name a member
// twice or hold a name it cannot read in place.
//
// Every parameter is a word or a few, never reassigned, so the closure holds
// them by value: building it is the one allocation the option adds to a
// call.
func (s *MCPServer) validatingHandler(registered *ServerTool, schema *cachedToolSchema, kept bool, sentRaw json.RawMessage, sentArguments any, next ToolHandlerFunc) ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		refusal, fault := s.judgeInChain(ctx, &registered.Tool, schema, kept, registered.ArgumentsOnDemand, sentRaw, sentArguments, &request, nil)
		if fault != nil {
			return nil, fault
		}
		if refusal != nil {
			return refusal, nil
		}
		return next(ctx, request)
	}
}

// judgeInChain validates request, the call a chain hands its innermost link,
// as validatingHandler tells, for tool, whose schema registration kept
// (schema, kept), and which reads its arguments on demand when onDemand is
// set. It returns the refusal to answer in place of the handler, nil to call
// it, or the input validation handler's fault. With since, the snapshot of
// a call validated before the chain, a call the chain did not change since
// is not validated again, so that the input validation handler is asked
// once for it (taskCheck.unchanged); a copy or a middleware's own decode
// is.
//
// When both the bytes it binds and the map the getters read fail, the input
// validation handler is asked once, about the violations of both.
func (s *MCPServer) judgeInChain(ctx context.Context, tool *mcp.Tool, schema *cachedToolSchema, kept, onDemand bool, sentRaw json.RawMessage, sentArguments any, request *mcp.CallToolRequest, since *taskCheck) (*mcp.CallToolResult, error) {
	roundTrip := (!sameBytes(request.Params.RawArguments, sentRaw) ||
		!sameArguments(request.Params.Arguments, sentArguments) ||
		hooksSeeCallArguments(s.hooks) || callOf(request.Params).Exposed) && !bindsSent(request.Params)
	if roundTrip && len(sentRaw) > 0 && !sameBytes(request.Params.RawArguments, sentRaw) && bytes.Equal(request.Params.RawArguments, sentRaw) {
		// A copy of the bytes sent, beside a map that holds their decode,
		// binds and reads what the call sent: it is judged as those bytes.
		sent := request.Params
		sent.RawArguments = sentRaw
		roundTrip = !bindsSent(sent)
	}
	if since != nil && since.unchanged(*request, roundTrip) {
		return nil, nil
	}
	var ranBytes bool
	var bytesErr error
	switch {
	case roundTrip && bindsBytes(request.Params):
		ranBytes, bytesErr = s.inputValidator.validateRegistered(*tool, schema, kept, asWritten(request.Params.RawArguments))
	case roundTrip && bindsNone(*request):
		ranBytes, bytesErr = s.inputValidator.validateRegistered(*tool, schema, kept, callArguments{})
	}
	ran, err := s.inputValidator.validateRegistered(*tool, schema, kept, argumentsToValidateAs(*request, onDemand, roundTrip))
	ran = ran || ranBytes
	if bytesErr != nil {
		err = bothFailures(bytesErr, err)
	}
	if ran {
		markRoundTripAs(&request.Params, roundTrip)
	}
	if err != nil {
		refusal, proceed, fault := s.answerInvalidInput(ctx, *tool, *request, err)
		if fault != nil {
			return nil, fault
		}
		if !proceed {
			return refusal, nil
		}
	}
	return nil, nil
}

// taskCheck is what the chain of a task-augmented call needs to validate it
// again under WithInputValidationInsideMiddleware: the tool, its schema as
// registration kept it, whether it reads its arguments on demand, and the
// call as validation before the task left it (take).
type taskCheck struct {
	tool           *mcp.Tool
	schema         *cachedToolSchema
	kept, onDemand bool
	// sentRaw and sentArguments are the call's own bytes and map, which a
	// call the chain did not change still holds, the same array and the
	// same map (unchanged).
	sentRaw       json.RawMessage
	sentArguments any
	// decodeSent and undecodable are the marks the call's own decode left on
	// its params, by which BindArguments tells whether the bytes bind
	// (argsdecode.Call's Sent and Undecodable): a request a middleware
	// decoded itself, given back the call's bytes and map, keeps its own.
	decodeSent  []byte
	undecodable bool
	// held says the bytes BindArguments bound were the ones sent, which
	// the map validation read held (bindsSent), so that the chain tells a
	// change in place as it tells one of a call that is not a task.
	// Otherwise, a hook's map or none sent, raw is a copy of RawArguments
	// and read the encoding of the map the getters read, readOK whether
	// there was one, to tell a change by: a middleware that puts the sent values back in a
	// map a hook changed has the bytes sent bind again, never judged. Such a
	// call pays a copy of its bytes and an encoding of its map when its task
	// starts, and another encoding when its chain reaches the link.
	held, readOK bool
	raw, read    []byte
}

// taskToolCheck is a task tool's taskCheck with the tool it points at.
type taskToolCheck struct {
	taskCheck
	def mcp.Tool
}

// take records request, the call as validation before its task left it.
func (c *taskCheck) take(request mcp.CallToolRequest) {
	c.sentRaw, c.sentArguments = request.Params.RawArguments, request.Params.Arguments
	call := callOf(request.Params)
	c.decodeSent, c.undecodable = call.Sent, call.Undecodable
	if c.held = bindsSent(request.Params); c.held {
		return
	}
	c.raw = bytes.Clone(request.Params.RawArguments)
	c.read, c.readOK = encodedRead(request)
}

// unchanged reports whether request, the call a task's chain hands its
// innermost link, is the call take recorded, unchanged since: its own
// bytes, the same array, and its own map, the same one, never a copy or a
// middleware's own decode, which hold the same and may bind otherwise, and
// its own decode's marks, which a middleware's own decode given back the
// call's bytes and map does not have. A held call must still bind those
// bytes beside a map that holds them (roundTrip false, bindsSent); any
// other, its bytes and its map must still encode as take recorded them.
func (c *taskCheck) unchanged(request mcp.CallToolRequest, roundTrip bool) bool {
	if !sameBytes(request.Params.RawArguments, c.sentRaw) || !sameArguments(request.Params.Arguments, c.sentArguments) {
		return false
	}
	if call := callOf(request.Params); !sameBytes(call.Sent, c.decodeSent) || call.Undecodable != c.undecodable {
		return false
	}
	if c.held {
		return !roundTrip
	}
	if !c.readOK || !bytes.Equal(request.Params.RawArguments, c.raw) {
		return false
	}
	read, ok := encodedRead(request)
	return ok && bytes.Equal(read, c.read)
}

// encodedRead returns the encoding of the arguments request's getters read
// (argumentsToValidateAs), and whether they encode.
func encodedRead(request mcp.CallToolRequest) ([]byte, bool) {
	arguments := request.Params.Arguments
	if arguments == nil {
		if m := request.GetArguments(); m != nil {
			arguments = m
		}
	}
	read, err := json.Marshal(arguments)
	return read, err == nil
}

// validatingTaskHandler returns next, a regular tool's handler run as a task,
// behind input validation of a call a middleware of its chain may have
// changed (judgeInChain): a refusal is the task's result.
func (s *MCPServer) validatingTaskHandler(check *taskCheck, next ToolHandlerFunc) ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		refusal, fault := s.judgeInChain(ctx, check.tool, check.schema, check.kept, check.onDemand, check.sentRaw, check.sentArguments, &request, check)
		if fault != nil {
			return nil, fault
		}
		if refusal != nil {
			return refusal, nil
		}
		return next(ctx, request)
	}
}

// validatingTaskToolHandler is validatingTaskHandler for a task tool's
// handler: a refusal is the task's result, carried as a CreateTaskResult's
// content, which tasks/result answers; structured content the refusal holds
// as bytes alone is carried as those bytes.
func (s *MCPServer) validatingTaskToolHandler(check *taskCheck, next TaskToolHandlerFunc) TaskToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
		refusal, fault := s.judgeInChain(ctx, check.tool, check.schema, check.kept, check.onDemand, check.sentRaw, check.sentArguments, &request, check)
		if fault != nil {
			return nil, fault
		}
		if refusal != nil {
			structured := refusal.StructuredContent
			if structured == nil && len(refusal.RawStructuredContent) > 0 {
				structured = refusal.RawStructuredContent
			}
			return &mcp.CreateTaskResult{Result: refusal.Result, Content: refusal.Content, StructuredContent: structured, IsError: refusal.IsError}, nil
		}
		return next(ctx, request)
	}
}

// callOf and rejoinCall are argsdecode's CallOf and Rejoin, and bindsBytes
// its BindsBytes, under the types package mcp set them with.
var (
	callOf     = argsdecode.CallOf.(func(mcp.CallToolParams) argsdecode.Call)
	rejoinCall = argsdecode.Rejoin.(func(mcp.CallToolParams, argsdecode.Call) mcp.CallToolParams)
	bindsBytes = argsdecode.BindsBytes.(func(mcp.CallToolParams) bool)
)

// bothFailures is the failure of a call whose bytes failed, bytesErr, and
// whose map the getters read failed too, mapErr, or passed when nil: one
// failure holding the violations of both, the bytes' first, so that the
// input validation handler is asked once.
func bothFailures(bytesErr, mapErr error) error {
	if mapErr == nil {
		return bytesErr
	}
	first, ok := errors.AsType[*inputInvalid](bytesErr)
	second, alsoOK := errors.AsType[*inputInvalid](mapErr)
	if !ok || !alsoOK {
		return bytesErr
	}
	first.also = second
	return first
}

// bindsNone reports whether BindArguments binds none of request's arguments
// while its getters read some: a middleware cleared RawArguments of a call
// to a tool that reads its arguments on demand, so the bind reads null.
func bindsNone(request mcp.CallToolRequest) bool {
	return len(request.Params.RawArguments) == 0 && request.Params.Arguments == nil && request.GetArguments() != nil
}

// asWritten is what input validation reads of raw, bytes BindArguments
// binds: their numbers as written, null as an empty object.
func asWritten(raw json.RawMessage) callArguments {
	if isNull(raw) {
		return callArguments{}
	}
	return callArguments{raw: raw}
}

// rejoining returns next, the handler a chain with a middleware of the
// user's ends in, behind the step that gives the request the chain hands it
// the marks of the call: params are the call's as the dispatcher held them. A
// middleware may hand down a request it built field by field, which lost
// them; BindArguments would then bind the bytes the client sent whatever the
// middleware left in the map, and RequireWholeInt take a float64 a hook set
// for the number the client wrote. Input validation inside the chain runs
// behind this step, on the request as the handler gets it.
//
// The closure holds the call's marks by value (argsdecode.Call): building it
// is the one allocation a call pays for having a middleware.
func rejoining[R any](params mcp.CallToolParams, next func(context.Context, mcp.CallToolRequest) (R, error)) func(context.Context, mcp.CallToolRequest) (R, error) {
	call := callOf(params)
	return func(ctx context.Context, request mcp.CallToolRequest) (R, error) {
		request.Params = rejoinCall(request.Params, call)
		return next(ctx, request)
	}
}

// sameBytes reports whether a and b are the same slice of the same bytes.
func sameBytes(a, b []byte) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// sameArguments reports whether seen is sent itself, sent being a call's
// Arguments as its decode left them: the same map or slice, or an equal
// scalar. Any other value, a map of another type among them, is not.
func sameArguments(seen, sent any) bool {
	switch sent := sent.(type) {
	case nil:
		return seen == nil
	case map[string]any:
		m, ok := seen.(map[string]any)
		return ok && reflect.ValueOf(m).UnsafePointer() == reflect.ValueOf(sent).UnsafePointer()
	case []any:
		l, ok := seen.([]any)
		return ok && len(l) == len(sent) && (len(l) == 0 || &l[0] == &sent[0])
	case string, float64, bool:
		// sent's type is comparable, so the comparison cannot panic.
		return seen == any(sent)
	}
	return false
}
