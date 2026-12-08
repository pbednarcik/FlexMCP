package server

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/pbednarcik/flexmcp/internal/argsdecode"
	"github.com/pbednarcik/flexmcp/mcp"
)

// errArgumentsNotAnObject is the reason a tools/call whose arguments are sent
// and are neither an object nor null is refused at its decode.
var errArgumentsNotAnObject = errors.New("arguments is not an object")

// decodeToolCall decodes message, a tools/call request, into request. A call
// to a tool registered with ServerTool.ArgumentsOnDemand keeps its arguments
// undecoded, for the getters; on a server none of whose tools ever did, the
// call is decoded as json.Unmarshal decodes it, at the cost of an atomic load.
//
// Arguments sent that are neither an object nor null are refused here, as
// params the decode cannot take: the CallToolRequest schema types them as an
// object, so the call is a protocol error before any hook, middleware or
// handler sees it. Null reads as arguments omitted.
func (s *MCPServer) decodeToolCall(message json.RawMessage, request *mcp.CallToolRequest) error {
	var err error
	if !s.argumentsOnDemand.Load() {
		err = json.Unmarshal(message, request)
	} else {
		argsdecode.SetOnDemand(&request.Params, s.readsArgumentsOnDemand)
		err = json.Unmarshal(message, request)
		argsdecode.SetOnDemand(&request.Params, nil)
	}
	if err != nil {
		return err
	}
	if err := argumentsShape(request.Params.RawArguments); err != nil {
		return err
	}
	if s.callArgumentsSeen() {
		// request is on the heap already: json.Unmarshal took it.
		argsdecode.MarkExposed(&request.Params)
	}
	return nil
}

// callArgumentsSeen reports whether a call's arguments can be changed between
// its decode and its handler: by a hook before the call, a middleware the user
// added, or an input validation handler, which may change the arguments it is
// given and let the call run. BindArguments then binds what they left. A
// server with an input validation handler has every call marked, not only
// those the handler let run: such a server pays the comparison on every
// typed call, which the mark cannot know in advance to spare.
func (s *MCPServer) callArgumentsSeen() bool {
	return hooksSeeCallArguments(s.hooks) || s.userToolMiddlewares.Load() > 0 || s.inputValidationHandler != nil
}

// beforeToolCall runs the hooks before a call on request. One that replaces
// the request with one it built has it given the mark of the call again, as
// a middleware has (rejoining), so that BindArguments binds what the hook
// left. RawArguments the hooks left that BindArguments would bind, other than
// the bytes the map was decoded from, become the call's arguments
// (argsdecode.FollowBytes): input validation judges what the handler binds.
// A server with no such hook pays nothing.
func (s *MCPServer) beforeToolCall(ctx context.Context, id any, request *mcp.CallToolRequest) {
	if !hooksSeeCallArguments(s.hooks) {
		s.hooks.beforeCallTool(ctx, id, request)
		return
	}
	call := callOf(request.Params)
	s.hooks.beforeCallTool(ctx, id, request)
	request.Params = rejoinCall(request.Params, call)
	var onDemand func(name string) bool
	if s.argumentsOnDemand.Load() {
		onDemand = s.readsArgumentsOnDemand
	}
	argsdecode.FollowBytes(&request.Params, onDemand)
}

// argumentsShape returns errArgumentsNotAnObject unless raw, the arguments a
// decode read, are absent, null or an object. The decoder hands a value over
// without the whitespace around it, and it accepted the value, so its first
// byte names its kind.
func argumentsShape(raw json.RawMessage) error {
	if len(raw) == 0 || raw[0] == '{' || raw[0] == 'n' {
		return nil
	}
	return errArgumentsNotAnObject
}

// mayLeaveArgumentsToTheGetters reports whether params, a call's, may carry
// arguments its decode left to the getters: sent, not in Arguments, on a
// server some tool of which opted in.
func (s *MCPServer) mayLeaveArgumentsToTheGetters(params *mcp.CallToolParams) bool {
	return params.Arguments == nil && len(params.RawArguments) > 0 && s.argumentsOnDemand.Load()
}

// argumentsAtOnce returns params with the Arguments a call decoded at once
// carries, when its decode left them to the getters, for a tool found, when
// the call reaches it, not to read them on demand: one registered again
// without ServerTool.ArgumentsOnDemand since the call was decoded. The
// dispatcher's copy of the call is given them too (settleToolCall). Only the
// calls that reach it move params to the heap.
func argumentsAtOnce(params mcp.CallToolParams) mcp.CallToolParams {
	argsdecode.AtOnce(&params)
	return params
}

// decodedArguments returns the Arguments a call decoded at once carries, for
// input validation, which reads arguments that are not an object as such a
// call carries them; the call is left as it is, so its handler and hooks
// still see what the tool's opt-in gives them. Only the calls that reach it
// move params to the heap.
func decodedArguments(params mcp.CallToolParams) any {
	return argsdecode.Decoded(&params)
}

// settleToolCall gives request, the dispatcher's own copy of a call, the
// Arguments argumentsAtOnce gave the handler's, so that the hooks after the
// call see what the handler saw. A call to a tool that opted in is left as
// it is.
func (s *MCPServer) settleToolCall(request *mcp.CallToolRequest) {
	if s.mayLeaveArgumentsToTheGetters(&request.Params) {
		argsdecode.Settle(&request.Params)
	}
}

// toolReadsArgumentsOnDemand reports whether the tool called name is
// registered with ServerTool.ArgumentsOnDemand.
func (s *MCPServer) toolReadsArgumentsOnDemand(name string) bool {
	s.toolsMu.RLock()
	tool := s.tools[name]
	onDemand := tool != nil && tool.ArgumentsOnDemand
	s.toolsMu.RUnlock()
	return onDemand
}

// noteArgumentsOnDemand turns on the per-call check of
// toolReadsArgumentsOnDemand once a tool in tools reads its arguments on
// demand. Called with toolsMu held.
func (s *MCPServer) noteArgumentsOnDemand(tools []ServerTool) {
	if s.argumentsOnDemand.Load() {
		return
	}
	for _, tool := range tools {
		if tool.ArgumentsOnDemand {
			s.readsArgumentsOnDemand = s.toolReadsArgumentsOnDemand
			s.argumentsOnDemand.Store(true)
			return
		}
	}
}
