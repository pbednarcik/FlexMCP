// Package argsdecode carries what the server needs of mcp's decoding of a
// tool call's arguments, so that neither package exports a name for it: the
// one-pass decoder input validation reads them with, and the way to decode a
// call whose tool reads its arguments on demand.
package argsdecode

// Numbers reads data, a tool call's arguments, in one pass into the value
// jsonschema.UnmarshalJSON builds of it, every number a json.Number of its
// literal as sent, and reports whether it could; when it could not, the
// caller decodes data itself. Package mcp sets it when it is initialised,
// before any package that imports mcp uses it.
var Numbers func(data []byte) (any, bool)

// SetOnDemand sets on params, a *mcp.CallToolParams about to be decoded, the
// function its decode asks whether the tool it names reads its arguments on
// demand; nil, after the decode, takes it away again. Package mcp sets it
// when it is initialised.
var SetOnDemand func(params any, onDemand func(name string) bool)

// AtOnce sets on params, a decoded *mcp.CallToolParams whose decode left its
// arguments to the getters, the Arguments a call decoded at once carries; it
// leaves any other params as they are. Package mcp sets it when it is
// initialised.
var AtOnce func(params any)

// Settle sets on params, a decoded *mcp.CallToolParams whose decode left its
// arguments to the getters, the Arguments AtOnce gave a copy of it, if AtOnce
// gave a copy any; it leaves any other params as they are. Package mcp sets
// it when it is initialised.
var Settle func(params any)

// Decoded returns the Arguments of params, a decoded *mcp.CallToolParams,
// decoding them from RawArguments when its decode left them to the getters,
// and changes nothing: for input validation, which reads them and publishes
// nothing. Package mcp sets it when it is initialised.
var Decoded func(params any) any

// MarkRoundTrip marks params, a *mcp.CallToolParams, as one whose arguments
// input validation judged as a round trip of a before-hook's map: the server
// calls it when it validates such a call, so that the strict integer getter
// knows a number in the map may stand for several literals. A request built in
// process, or decoded again, carries no mark. Package mcp sets it when it is
// initialised.
var MarkRoundTrip func(params any)

// MarkExposed marks params, a *mcp.CallToolParams, as one a hook or a
// middleware of the server can see: BindArguments then binds the arguments
// they left when these no longer hold what the client sent. It takes the sum
// of the bytes sent, so it is called before any of them runs. Package mcp
// sets it when it is initialised.
var MarkExposed func(params any)

// BindsSent holds a func(mcp.CallToolParams) bool, which reports whether
// BindArguments binds the params' RawArguments as the bytes the map, built or
// left to the getters, was decoded from: the call's own or a hook's that
// FollowBytes took, marked by MarkExposed, unwritten since their sum, that
// decode, beside a map that still holds them. Input validation then judges
// those bytes as written, as it judges a call no hook saw. It takes the
// params by value, as CallOf does. Package mcp sets it when it is
// initialised.
var BindsSent any

// BindsBytes holds a func(mcp.CallToolParams) bool, which reports whether
// BindArguments binds the params' RawArguments rather than the map: they are
// set and the map, built or left to the getters, does not differ from the
// bytes the call's decode read, or was never compared with them. Bytes a hook
// or middleware rewrote in their own array or replaced, and those of a
// request built around new bytes alone, are bound so; a hook's bytes that do
// not decode, on which BindArguments fails, are not. It takes the params by
// value, as CallOf does. Package mcp sets it when it is initialised.
var BindsBytes any

// FollowBytes is called by the server on params, a *mcp.CallToolParams, once
// the hooks before the call ran on a call MarkExposed marked. When they left
// RawArguments that are not the bytes the map was decoded from, or bytes
// where none were sent, and that BindArguments would bind, the map input
// validation, the getters and BindArguments read is decoded from them, and
// they become the bytes a later change is compared against. onDemand, nil on
// a server none of whose tools reads its arguments on demand, tells by name
// a tool that does, whose call that sent no arguments leaves the hook's
// bytes to the getters. Package mcp sets it when it is initialised.
var FollowBytes func(params any, onDemand func(name string) bool)

// Call is what a tools/call's params hold of their call that a request built
// from their fields does not: Sent, the bytes of the arguments the decode
// read, which stay the client's whatever a hook made of RawArguments since;
// Raw and Arguments, the params' RawArguments and Arguments when it was
// taken; Getters, what the decode left to the getters, nil for a call decoded
// at once; RoundTrip, the mark MarkRoundTrip sets; SentSum, the hash of
// Sent's bytes MarkExposed took, which tells bytes rewritten in their own
// array since; Exposed, whether MarkExposed marked the params, without
// which SentSum is not set; Undecodable, whether Sent are bytes a hook
// left that do not decode, on which BindArguments fails; SentRepeat, what
// the decode that read Sent noted of a member named twice in them; and
// RepeatSum, the sum of Sent that decode took, for which alone the note
// holds. It is small enough for a closure to hold by value.
type Call struct {
	Sent, Raw                       []byte
	Arguments, Getters              any
	SentSum                         uint64
	RoundTrip, Exposed, Undecodable bool
	SentRepeat                      uint8
	RepeatSum                       uint64
}

// CallOf holds a func(mcp.CallToolParams) Call, the Call of params. Rejoin
// holds a func(handed mcp.CallToolParams, call Call) mcp.CallToolParams:
// handed, the params of the request a middleware handed down, with the marks
// of the call they belong to when the middleware built them, so that they
// lost those of the call's own; built without Arguments around the call's
// bytes, they are given the call's too. Both take and return the params by
// value, which keeps a request on its caller's stack where a pointer handed
// to a func variable would move it to the heap; the type cannot be named
// here, so the server asserts each once. Package mcp sets them when it is
// initialised.
var CallOf, Rejoin any
