package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/pbednarcik/flexmcp/mcp"
)

// InputValidationHandler answers a tools/call whose arguments failed input
// validation. It runs only then, before the middleware, with the request's
// context, or, under WithInputValidationInsideMiddleware, as the innermost
// middleware, with the context the chain hands the tool handler, once a
// validation pass: a task-augmented call a middleware of its chain changed
// is validated before its task is created and again inside the chain, so
// the handler may be asked twice for it. It may run concurrently and must be
// safe for concurrent use. With refuse true, result
// answers the call as a tool execution error, IsError forced, limited by
// WithToolResultSizeLimit; nil answers the default text. A result setting
// Task, InputRequests, RequestState or ResultType is a fault, as is a panic,
// recovered even without WithRecovery: both answer -32603, which the error
// hooks see; inside the middleware the fault is the error the middleware
// gets. With refuse false, result is ignored and the call runs as if it had
// passed, and the tool handler takes on the duty to validate.
type InputValidationHandler func(ctx context.Context, tool mcp.Tool, args CallArguments, failure InputValidationFailure) (result *mcp.CallToolResult, refuse bool)

// CallArguments are a failing call's arguments as the hook sees them; read-only.
type CallArguments struct {
	// Effective is the object validation checked, after any before-call or
	// before-any hook, or a middleware's replacement of the arguments under
	// WithInputValidationInsideMiddleware: {} for null or none, nil for a
	// non-object. A number is a float64, or a json.Number in a map such a
	// hook or replacement left that no longer holds what the bytes decode
	// to, in process, or, within
	// WithMaxValidatedValues, when any number sent has an exponent or over 15
	// digits: accept both. A number the schema does not restrict to integer
	// that failed as the float64 nearest it (WithInputSchemaValidation) is
	// that float64, and so is every number, integers too, once deciding which
	// are restricted passes its bound, decided by the call and the schema
	// alone. Where bytes a middleware left bind and both they and the map
	// beside them fail, it is the bytes' object, and the failure lists the
	// violations of both, each read from its own.
	Effective map[string]any
	// Raw is the call's bytes once the before-call and before-any hooks ran,
	// shared with the request: the client's, unless a hook left others,
	// bytes that do not decode included, beside which Effective is {}; nil in
	// process.
	// Under WithInputValidationInsideMiddleware it is the RawArguments the
	// chain handed down, a middleware's replacement if it made one.
	Raw json.RawMessage
}

// WithInputValidationHandler enables validation as WithInputSchemaValidation
// does and answers its failures with h; a nil h answers the default refusal.
func WithInputValidationHandler(h InputValidationHandler) ServerOption {
	return func(s *MCPServer) {
		s.inputValidationHandler = h
		WithInputSchemaValidation()(s)
	}
}

// answerInvalidInput answers err: a refusal, proceed, or a fault for -32603.
func (s *MCPServer) answerInvalidInput(ctx context.Context, tool mcp.Tool, request mcp.CallToolRequest, err error) (result *mcp.CallToolResult, proceed bool, fault error) {
	inv, ok := errors.AsType[*inputInvalid](err)
	if s.inputValidationHandler == nil || !ok {
		return validationToolResult(err), false, nil
	}
	result, refuse, fault := callInputValidationHandler(ctx, s.inputValidationHandler, tool, inv, request.Params.RawArguments)
	switch {
	case fault != nil:
		return nil, false, fault
	case !refuse:
		return nil, true, nil
	case result == nil:
		return validationToolResult(err), false, nil
	}
	if field := resultAnswerField(result); field != "" {
		return nil, false, fmt.Errorf("input validation handler of tool %s refused with a result that sets %s", tool.Name, field)
	}
	if !result.IsError {
		// The handler's result may be one it shares, so it is not written to.
		refusal := *result
		refusal.IsError = true
		result = &refusal
	}
	return result, false, nil
}

// callInputValidationHandler calls h on inv, any panic returned as fault.
func callInputValidationHandler(ctx context.Context, h InputValidationHandler, tool mcp.Tool, inv *inputInvalid, raw json.RawMessage) (result *mcp.CallToolResult, refuse bool, fault error) {
	defer func() {
		if r := recover(); r != nil {
			result, refuse, fault = nil, false, fmt.Errorf("panic recovered answering the input validation failure of tool %s: %v", tool.Name, r)
		}
	}()
	effective, _ := inv.instance.(map[string]any)
	result, refuse = h(ctx, tool, CallArguments{Effective: effective, Raw: raw}, projectFailure(inv))
	return result, refuse, nil
}

// resultAnswerField names a task or input-required field result sets, or "".
func resultAnswerField(result *mcp.CallToolResult) string {
	switch {
	case result.Task != nil:
		return "Task"
	case result.InputRequests != nil:
		return "InputRequests"
	case result.RequestState != "":
		return "RequestState"
	case result.ResultType != "":
		return "ResultType"
	}
	return ""
}
