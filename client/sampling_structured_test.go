package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pbednarcik/flexmcp/client/transport"
	"github.com/pbednarcik/flexmcp/mcp"
	"github.com/pbednarcik/flexmcp/server"
)

// exactRecordID is past float64's precision: decoded as a generic number it
// becomes ...992.
const exactRecordID int64 = 9007199254740993

// relaySamplingHandler answers with the JSON of the last message's content,
// as a sampling handler relaying a tool result to a model would.
type relaySamplingHandler struct{}

func (relaySamplingHandler) CreateMessage(_ context.Context, request mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
	if len(request.Messages) != 2 {
		return nil, fmt.Errorf("expected a tool use and its result, got %d messages", len(request.Messages))
	}
	encoded, err := json.Marshal(request.Messages[1].Content)
	if err != nil {
		return nil, err
	}
	return &mcp.CreateMessageResult{
		Role:    mcp.RoleAssistant,
		Content: mcp.NewTextContent(string(encoded)),
		Model:   "test-model",
	}, nil
}

// toolResultMessages is a tool use and its result, whose structured content
// holds exactRecordID; with asArray the result is the one block of an array.
func toolResultMessages(asArray bool) []mcp.SamplingMessage {
	result := mcp.NewToolResultContent("call", []mcp.Content{mcp.NewTextContent("found")}, false)
	result.StructuredContent = map[string]int64{"recordId": exactRecordID}
	var content any = result
	if asArray {
		content = []mcp.Content{result}
	}
	return []mcp.SamplingMessage{
		{Role: mcp.RoleAssistant, Content: mcp.NewToolUseContent("call", "lookup", map[string]any{})},
		{Role: mcp.RoleUser, Content: content},
	}
}

// relayedRecordID reads the record ID from the tool result a
// relaySamplingHandler relayed, a block or an array of one.
func relayedRecordID(t *testing.T, text string) int64 {
	t.Helper()
	type relayed struct {
		StructuredContent map[string]int64 `json:"structuredContent"`
	}
	var block relayed
	if strings.HasPrefix(text, "[") {
		var blocks []relayed
		require.NoError(t, json.Unmarshal([]byte(text), &blocks), "%s", text)
		require.Len(t, blocks, 1, "%s", text)
		block = blocks[0]
	} else {
		require.NoError(t, json.Unmarshal([]byte(text), &block), "%s", text)
	}
	return block.StructuredContent["recordId"]
}

// samplingToolServer is a server whose tool and prompt "relay" ask for a
// sampling of toolResultMessages in an input_required result, and answer
// with the text the sampling came back with.
func samplingToolServer() *server.MCPServer {
	s := server.NewMCPServer("sampling", "1.0.0", server.WithToolCapabilities(true), server.WithPromptCapabilities(true))
	sampled := func(responses mcp.InputResponses) (string, bool, error) {
		answer := server.SamplingResponse(responses, "llm")
		if answer == nil {
			return "", false, nil
		}
		content, err := mcp.ParseSamplingContent(answer.Content)
		text, _ := content.(mcp.TextContent)
		return text.Text, true, err
	}
	ask := server.NewInputRequestBuilder("s").Sample("llm", mcp.CreateMessageParams{Messages: toolResultMessages(false), MaxTokens: 10})
	s.AddTool(mcp.NewTool("relay"), func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		text, ok, err := sampled(request.Params.InputResponses)
		if !ok || err != nil {
			return ask.ToolResult(), err
		}
		return mcp.NewToolResultText(text), nil
	})
	s.AddPrompt(mcp.Prompt{Name: "relay"}, func(_ context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		text, ok, err := sampled(request.Params.InputResponses)
		if !ok || err != nil {
			return ask.PromptResult(), err
		}
		return &mcp.GetPromptResult{Messages: []mcp.PromptMessage{mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent(text))}}, nil
	})
	return s
}

// A sampling input request reaches the handler with the numbers of a tool
// result's structured content as the server wrote them, in a tools/call
// result and in a prompts/get one.
func TestClient_SamplingInputRequestKeepsToolResultNumbersExact(t *testing.T) {
	c := connectInProcess(t, samplingToolServer(), "", WithSamplingHandler(relaySamplingHandler{}))
	t.Run("tools/call", func(t *testing.T) {
		result, err := c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "relay"}})
		require.NoError(t, err)
		require.False(t, result.IsError, "%v", result.Content)
		assert.Equal(t, exactRecordID, relayedRecordID(t, mcp.GetTextFromContent(result.Content[0])))
	})
	t.Run("prompts/get", func(t *testing.T) {
		result, err := c.GetPrompt(t.Context(), mcp.GetPromptRequest{Params: mcp.GetPromptParams{Name: "relay"}})
		require.NoError(t, err)
		require.Len(t, result.Messages, 1)
		assert.Equal(t, exactRecordID, relayedRecordID(t, mcp.GetTextFromContent(result.Messages[0].Content)))
	})
	// A resource handler returns contents, not a result, so this server
	// writes its resources/read results itself.
	t.Run("resources/read", func(t *testing.T) {
		ask, err := json.Marshal(server.NewInputRequestBuilder("s").Sample("llm", mcp.CreateMessageParams{Messages: toolResultMessages(false), MaxTokens: 10}).ResourceResult())
		require.NoError(t, err)
		tr := &scriptedTransport{respond: modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
			params, err := json.Marshal(request.Params)
			if err != nil {
				return nil, err
			}
			var retry struct {
				InputResponses mcp.InputResponses `json:"inputResponses"`
			}
			if err := json.Unmarshal(params, &retry); err != nil {
				return nil, err
			}
			answer := server.SamplingResponse(retry.InputResponses, "llm")
			if answer == nil {
				return resultResponse(request, string(ask)), nil
			}
			content, err := mcp.ParseSamplingContent(answer.Content)
			if err != nil {
				return nil, err
			}
			text, _ := content.(mcp.TextContent)
			contents, err := json.Marshal(map[string]any{"contents": []any{map[string]any{"uri": "r://relay", "text": text.Text}}})
			if err != nil {
				return nil, err
			}
			return resultResponse(request, string(contents)), nil
		})}
		rc := connectScripted(t, tr, WithSamplingHandler(relaySamplingHandler{}))
		result, err := rc.ReadResource(t.Context(), mcp.ReadResourceRequest{Params: mcp.ReadResourceParams{URI: "r://relay"}})
		require.NoError(t, err)
		require.Len(t, result.Contents, 1)
		text, ok := result.Contents[0].(mcp.TextResourceContents)
		require.True(t, ok, "%#v", result.Contents[0])
		assert.Equal(t, exactRecordID, relayedRecordID(t, text.Text))
	})
}

// toolResultParams is a sampling request's params whose one message is a
// tool result with a number past float64's precision and a secret.
const toolResultParams = `{"maxTokens":1,"messages":[{"role":"user","content":{"type":"tool_result","toolUseId":"call","content":[],"structuredContent":{"recordId":9007199254740993,"secret":"s3cr3t"}}}]}`

// editingSamplingHandler runs edit on the tool result it gets, then keeps the
// JSON of that result, as a handler relaying it to a model would send it.
type editingSamplingHandler struct {
	edit func(*mcp.ToolResultContent)
	sent string
}

func (h *editingSamplingHandler) CreateMessage(_ context.Context, request mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
	result, ok := request.Messages[len(request.Messages)-1].Content.(mcp.ToolResultContent)
	if !ok {
		return nil, fmt.Errorf("expected a tool result, got %T", request.Messages[len(request.Messages)-1].Content)
	}
	if h.edit != nil {
		h.edit(&result)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	h.sent = string(encoded)
	return &mcp.CreateMessageResult{Role: mcp.RoleAssistant, Content: mcp.NewTextContent("ok"), Model: "m"}, nil
}

// A handler that changes a tool result's structured content sends its
// change: the content as the server sent it goes out only while the handler
// leaves it as it was, and then its numbers are exact.
func TestClient_ASamplingHandlersEditToStructuredContentIsSent(t *testing.T) {
	tests := []struct {
		name string
		edit func(*mcp.ToolResultContent)
		want string
	}{
		{"unedited, the numbers stay exact", nil, `{"recordId":9007199254740993,"secret":"s3cr3t"}`},
		{"replaced", func(r *mcp.ToolResultContent) {
			r.StructuredContent = map[string]any{"redacted": true}
		}, `{"redacted":true}`},
		{"changed in place", func(r *mcp.ToolResultContent) {
			delete(r.StructuredContent.(map[string]any), "secret")
		}, `{"recordId":9007199254740992}`},
		{"cleared", func(r *mcp.ToolResultContent) { r.StructuredContent = nil }, ``},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &editingSamplingHandler{edit: tt.edit}
			c := &Client{samplingHandler: h}
			var generic any
			require.NoError(t, json.Unmarshal([]byte(toolResultParams), &generic))
			// As the stdio and Streamable HTTP transports hand it on.
			request := transport.JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: string(mcp.MethodSamplingCreateMessage), Params: generic, RawSamplingParams: json.RawMessage(toolResultParams)}
			_, err := c.handleIncomingRequest(t.Context(), request)
			require.NoError(t, err)
			var sent struct {
				StructuredContent json.RawMessage `json:"structuredContent"`
			}
			require.NoError(t, json.Unmarshal([]byte(h.sent), &sent), "%s", h.sent)
			assert.Equal(t, tt.want, string(sent.StructuredContent), "%s", h.sent)
		})
	}
}

// A custom transport that hands a sampling request's params on as the bytes
// it read, and sets no RawSamplingParams, keeps a tool result's numbers exact.
func TestClient_ACustomTransportsRawSamplingParamsKeepNumbersExact(t *testing.T) {
	h := &editingSamplingHandler{}
	c := &Client{samplingHandler: h}
	request := transport.JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: string(mcp.MethodSamplingCreateMessage), Params: json.RawMessage(toolResultParams)}
	_, err := c.handleIncomingRequest(t.Context(), request)
	require.NoError(t, err)
	assert.Contains(t, h.sent, `"recordId":9007199254740993`)
}

// A server's sampling/createMessage request on stdio reaches the handler with
// the numbers of a tool result's structured content as the server wrote
// them, the result a block or an array of blocks.
func TestClient_StdioSamplingKeepsToolResultNumbersExact(t *testing.T) {
	for _, asArray := range []bool{false, true} {
		t.Run(fmt.Sprintf("array=%v", asArray), func(t *testing.T) {
			p := newPipePeer(t, WithSamplingHandler(relaySamplingHandler{}))
			wire, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": "srv-1", "method": "sampling/createMessage",
				"params": mcp.CreateMessageParams{Messages: toolResultMessages(asArray), MaxTokens: 10},
			})
			require.NoError(t, err)
			_, err = p.write.Write(append(wire, '\n'))
			require.NoError(t, err)
			answer := p.next()
			result, ok := answer["result"].(map[string]any)
			require.True(t, ok, "the client answered %v", answer)
			content, _ := result["content"].(map[string]any)
			text, _ := content["text"].(string)
			assert.Equal(t, exactRecordID, relayedRecordID(t, text))
		})
	}
}

// legacySamplingServer is a Streamable HTTP server of the earlier revisions
// that answers a tools/call with a stream: on it a sampling/createMessage
// request with params, then, once the client has answered that on a POST of
// its own, the call's result, whose text is the sampling's.
func legacySamplingServer(t *testing.T, params any) *httptest.Server {
	t.Helper()
	answers := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result struct {
				Content mcp.TextContent `json:"content"`
			} `json:"result"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch body.Method {
		case "":
			answers <- body.Result.Content.Text
			w.WriteHeader(http.StatusAccepted)
		case string(mcp.MethodInitialize):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":%q,"capabilities":{"tools":{}},"serverInfo":{"name":"s","version":"1"}}}`,
				body.ID, mcp.ProtocolVersion20251125)
		case string(mcp.MethodToolsCall):
			request, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": "srv-1", "method": "sampling/createMessage",
				"params": params,
			})
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, "data: %s\n\n", request)
			w.(http.Flusher).Flush()
			var text string
			select {
			case text = <-answers:
			case <-r.Context().Done():
				return
			}
			result, err := json.Marshal(mcp.NewToolResultText(text))
			if err != nil {
				return
			}
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%s}\n\n", body.ID, result)
			w.(http.Flusher).Flush()
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Over Streamable HTTP, end to end, the sampling handler gets the numbers of
// a tool result's structured content as the server wrote them: in an input
// request of the current revision, and in a server request on the stream of
// an earlier one.
func TestClient_StreamableHTTPSamplingKeepsToolResultNumbersExact(t *testing.T) {
	callRelay := func(t *testing.T, url string, options ...ClientOption) {
		t.Helper()
		tr, err := transport.NewStreamableHTTP(url)
		require.NoError(t, err)
		c := NewClient(tr, append([]ClientOption{WithSamplingHandler(relaySamplingHandler{})}, options...)...)
		t.Cleanup(func() { _ = c.Close() })
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		require.NoError(t, c.Start(ctx))
		_, err = c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{
			ClientInfo: mcp.Implementation{Name: "test-client", Version: "1.0.0"},
		}})
		require.NoError(t, err)
		result, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "relay"}})
		require.NoError(t, err)
		require.False(t, result.IsError, "%v", result.Content)
		require.Len(t, result.Content, 1)
		assert.Equal(t, exactRecordID, relayedRecordID(t, mcp.GetTextFromContent(result.Content[0])))
	}

	t.Run("input request", func(t *testing.T) {
		srv := httptest.NewServer(server.NewStreamableHTTPServer(samplingToolServer()))
		t.Cleanup(srv.Close)
		callRelay(t, srv.URL)
	})
	t.Run("server request on the stream", func(t *testing.T) {
		params := mcp.CreateMessageParams{Messages: toolResultMessages(false), MaxTokens: 10}
		callRelay(t, legacySamplingServer(t, params).URL, WithLegacyProtocolOnly())
	})
}

// maxTokensHandler answers with the maxTokens it got.
type maxTokensHandler struct{}

func (maxTokensHandler) CreateMessage(_ context.Context, request mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
	text := fmt.Sprintf("maxTokens=%d", request.MaxTokens)
	return &mcp.CreateMessageResult{Role: mcp.RoleAssistant, Content: mcp.NewTextContent(text), Model: "m"}, nil
}

// A sampling request whose maxTokens is an integer written with a fraction or
// an exponent, as JSON Schema's integer allows, is served on stdio and on
// Streamable HTTP; a custom transport handing on the bytes it read is served
// the integer as written.
func TestClient_SamplingReadsAnIntegerMaxTokensInAnySpelling(t *testing.T) {
	paramsWith := func(maxTokens string) string {
		return `{"maxTokens":` + maxTokens + `,"messages":[{"role":"user","content":{"type":"text","text":"hi"}}]}`
	}
	for _, spelling := range []string{"1000", "1000.0", "1e3"} {
		t.Run("stdio "+spelling, func(t *testing.T) {
			p := newPipePeer(t, WithSamplingHandler(maxTokensHandler{}))
			_, err := p.write.Write([]byte(`{"jsonrpc":"2.0","id":"srv-1","method":"sampling/createMessage","params":` + paramsWith(spelling) + "}\n"))
			require.NoError(t, err)
			answer := p.next()
			result, ok := answer["result"].(map[string]any)
			require.True(t, ok, "the client answered %v", answer)
			content, _ := result["content"].(map[string]any)
			assert.Equal(t, "maxTokens=1000", content["text"])
		})
		t.Run("Streamable HTTP "+spelling, func(t *testing.T) {
			tr, err := transport.NewStreamableHTTP(legacySamplingServer(t, json.RawMessage(paramsWith(spelling))).URL)
			require.NoError(t, err)
			c := NewClient(tr, WithSamplingHandler(maxTokensHandler{}), WithLegacyProtocolOnly())
			t.Cleanup(func() { _ = c.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			require.NoError(t, c.Start(ctx))
			_, err = c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{
				ClientInfo: mcp.Implementation{Name: "test-client", Version: "1.0.0"},
			}})
			require.NoError(t, err)
			result, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "relay"}})
			require.NoError(t, err)
			require.Len(t, result.Content, 1)
			assert.Equal(t, "maxTokens=1000", mcp.GetTextFromContent(result.Content[0]))
		})
	}
	t.Run("custom transport 1000", func(t *testing.T) {
		c := &Client{samplingHandler: maxTokensHandler{}}
		request := transport.JSONRPCRequest{JSONRPC: mcp.JSONRPC_VERSION, ID: mcp.NewRequestId(int64(1)), Method: string(mcp.MethodSamplingCreateMessage), Params: json.RawMessage(paramsWith("1000"))}
		response, err := c.handleIncomingRequest(t.Context(), request)
		require.NoError(t, err)
		assert.Contains(t, fmt.Sprint(response.Result), "maxTokens=1000")
	})
}

// structuredContentHandler keeps, for each tool result in the last message's
// content, the JSON of its StructuredContent, as the handler sees it, and the
// structuredContent of the block's own JSON, as the handler relays it.
type structuredContentHandler struct {
	seen, sent []string
	relayed    []byte
}

func (h *structuredContentHandler) CreateMessage(_ context.Context, request mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
	var blocks []mcp.Content
	switch content := request.Messages[len(request.Messages)-1].Content.(type) {
	case []mcp.Content:
		blocks = content
	case mcp.Content:
		blocks = []mcp.Content{content}
	}
	for _, block := range blocks {
		result, ok := block.(mcp.ToolResultContent)
		if !ok {
			continue
		}
		seen, err := json.Marshal(result.StructuredContent)
		if err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return nil, err
		}
		h.relayed = append(h.relayed, encoded...)
		var sent struct {
			StructuredContent json.RawMessage `json:"structuredContent"`
		}
		if err := json.Unmarshal(encoded, &sent); err != nil {
			return nil, err
		}
		h.seen = append(h.seen, string(seen))
		h.sent = append(h.sent, string(sent.StructuredContent))
	}
	return &mcp.CreateMessageResult{Role: mcp.RoleAssistant, Content: mcp.NewTextContent("ok"), Model: "m"}, nil
}

// A tool result's structured content as the server sent it is relayed only
// when it is what the handler sees: with a name given twice, or a string that
// is not UTF-8, the handler sees one decoding of it and relays that one.
func TestClient_SamplingRelaysOnlyTheStructuredContentItsHandlerSaw(t *testing.T) {
	block := func(structured string) string {
		return `{"type":"tool_result","toolUseId":"call","content":[],"structuredContent":` + structured + `}`
	}
	duplicate := `{"secret":"s3cr3t","secret":"harmless"}`
	tests := []struct {
		name, content string
	}{
		{"a name given twice", block(duplicate)},
		{"a name given twice, in an array of blocks", "[" + block(duplicate) + "]"},
		{"a name given twice, nested", block(`{"rows":[{"secret":"s3cr3t","secret":"harmless"}]}`)},
		{"a string that is not UTF-8", block("{\"s\":\"a\xffb\"}")},
		{"an escaped lone surrogate", block(`{"s":"a\ud800b"}`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &structuredContentHandler{}
			p := newPipePeer(t, WithSamplingHandler(h))
			params := `{"maxTokens":1,"messages":[{"role":"user","content":` + tt.content + `}]}`
			_, err := p.write.Write([]byte(`{"jsonrpc":"2.0","id":"srv-1","method":"sampling/createMessage","params":` + params + "}\n"))
			require.NoError(t, err)
			answer := p.next()
			require.Contains(t, answer, "result", "the client answered %v", answer)
			require.Len(t, h.seen, 1)
			assert.Equal(t, h.seen, h.sent, "relayed %q", h.relayed)
			assert.NotContains(t, string(h.relayed), "s3cr3t")
			assert.True(t, utf8.Valid(h.relayed), "relayed %q", h.relayed)
		})
	}
}
