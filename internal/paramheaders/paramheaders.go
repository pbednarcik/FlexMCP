// Package paramheaders carries what the client needs of mcp's reading of a
// tool's x-mcp-header bindings, so that mcp exports no name for it.
package paramheaders

// BindingsWithin holds a func(tool *mcp.Tool, budget int)
// ([]mcp.ParamHeaderBinding, bool): the bindings
// mcp.ExtractParamHeaderBindings returns, built only when they take at most
// budget bytes as the client's tool cache counts them (each binding, its
// header, and each element of its path with its string header), and false
// with no bindings when they would take more: they are counted before any is
// built. A server picks how deep the
// bindings of the tools it lists go, and the paths of a chain bound at every
// level take the square of its depth. The types cannot be named here, so the
// client asserts it once. Package mcp sets it when it is initialised.
var BindingsWithin any

// MayHold is mcp's mayHoldParamHeaderTool, a func(*mcp.Tool) bool: false
// when a tool's input schema cannot hold an x-mcp-header key, so it binds
// nothing and the client indexes no listing for it.
var MayHold any
