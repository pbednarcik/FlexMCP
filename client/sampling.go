package client

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/pbednarcik/flexmcp/mcp"
)

// SamplingHandler defines the interface for handling sampling requests from servers.
// Clients can implement this interface to provide LLM sampling capabilities to servers.
//
// Sampling is Deprecated in protocol version 2026-07-28: new servers call
// their LLM provider directly.
//
// A tool result in a request's messages that the server sent with structured
// content, in an input request or as a request over stdio or Streamable HTTP,
// has RawStructuredContent set to that content as sent, and is marshaled from
// it while StructuredContent is left as it was and those bytes read strictly
// as it: a number past float64's precision is exact there, not in
// StructuredContent. A handler that changes or replaces StructuredContent has
// its change marshaled instead.
type SamplingHandler interface {
	// CreateMessage handles a sampling request from the server and returns the generated message.
	// The implementation should:
	// 1. Validate the request parameters
	// 2. Let a human deny the request (human-in-the-loop), and rate-limit
	// 3. Select an appropriate model based on preferences
	// 4. Generate the response using the selected model, capping the
	//    iterations of a tool-use loop and handling sensitive data with care
	// 5. Return the result with model information and stop reason
	CreateMessage(ctx context.Context, request mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error)
}

// WithSamplingHandler sets the sampling handler for the client.
// When set, the client declares the sampling capability, unless the
// capabilities it was given declare it already: in the initialize handshake
// on a legacy connection, and in every request's _meta on protocol version
// 2026-07-28.
func WithSamplingHandler(handler SamplingHandler) ClientOption {
	return func(c *Client) {
		c.samplingHandler = handler
	}
}

// keepSamplingInputJSON returns requests with each sampling request's
// messages typed, as its handler gets them, and each tool result among them
// that has structured content given that content as result, the
// input_required result the requests came in, holds it. requests itself is
// not changed. A request whose content does not parse is left as it is, for
// its handler call to refuse.
func keepSamplingInputJSON(requests mcp.InputRequests, result json.RawMessage) mcp.InputRequests {
	sampling := false
	for _, request := range requests {
		sampling = sampling || (request.Method == mcp.MethodSamplingCreateMessage && request.Sampling != nil)
	}
	if !sampling {
		return requests
	}
	var sent struct {
		InputRequests map[string]struct {
			Params json.RawMessage `json:"params"`
		} `json:"inputRequests"`
	}
	if json.Unmarshal(result, &sent) != nil {
		return requests
	}
	kept := maps.Clone(requests)
	for id, request := range kept {
		wire, ok := sent.InputRequests[id]
		if !ok || request.Method != mcp.MethodSamplingCreateMessage || request.Sampling == nil {
			continue
		}
		params, err := typedSamplingParams(*request.Sampling)
		if err != nil {
			continue
		}
		keepStructuredContentJSON(params.Messages, wire.Params)
		request.Sampling = &params
		kept[id] = request
	}
	return kept
}

// keepStructuredContentJSON gives each tool result among messages, their
// content typed, that has structured content that content as params, the
// sampling params messages were decoded from, holds it, so a number past
// float64's precision reaches the handler, and goes back out, exact.
func keepStructuredContentJSON(messages []mcp.SamplingMessage, params json.RawMessage) {
	var sent struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(params, &sent) != nil || len(sent.Messages) != len(messages) {
		return
	}
	for i := range messages {
		messages[i].Content = keepToolResultJSON(messages[i].Content, sent.Messages[i].Content)
	}
}

// keepToolResultJSON returns content, a message's typed content, with each
// tool result in it that has structured content given that content as sent,
// the message's content as the server sent it, holds it. The member is
// matched by its exact name, as the decode that typed content matched it.
func keepToolResultJSON(content any, sent json.RawMessage) any {
	switch blocks := content.(type) {
	case mcp.ToolResultContent:
		var fields map[string]json.RawMessage
		if blocks.StructuredContent != nil && json.Unmarshal(sent, &fields) == nil {
			blocks.RawStructuredContent = fields["structuredContent"]
		}
		return blocks
	case []mcp.Content:
		var fields []map[string]json.RawMessage
		for i, block := range blocks {
			result, ok := block.(mcp.ToolResultContent)
			if !ok || result.StructuredContent == nil {
				continue
			}
			if fields == nil && (json.Unmarshal(sent, &fields) != nil || len(fields) != len(blocks)) {
				return blocks
			}
			result.RawStructuredContent = fields[i]["structuredContent"]
			blocks[i] = result
		}
	}
	return content
}
