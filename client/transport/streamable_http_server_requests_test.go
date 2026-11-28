package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// serverRequestsServer is a Streamable HTTP server of the earlier revisions
// that answers a tools/call with a stream of server requests: calls is
// written on that stream, then the stream waits for end before it answers
// the call. Every POST without a method is the client's answer to a server
// request and is handed to answers. A tools/list request, which a handler
// may send, is handed to list, which writes its stream.
func serverRequestsServer(t *testing.T, calls []string, end <-chan struct{}, answers func(map[string]any), list func(w http.ResponseWriter, id any)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch body["method"] {
		case nil:
			answers(body)
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			list(w, body["id"])
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			for _, call := range calls {
				fmt.Fprintf(w, "data: %s\n\n", call)
			}
			w.(http.Flusher).Flush()
			select {
			case <-end:
			case <-r.Context().Done():
				return
			}
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{\"content\":[]}}\n\n", body["id"])
			w.(http.Flusher).Flush()
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// callTool starts client and sends it a tools/call; the call's error is sent
// on the channel returned.
func callTool(ctx context.Context, t *testing.T, client *StreamableHTTP) <-chan error {
	t.Helper()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := client.SendRequest(ctx, JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId(int64(1)), Method: "tools/call", Params: map[string]any{"name": "x"}})
		done <- err
	}()
	return done
}

// errorCode is the JSON-RPC error code of an answer the test server
// received, or 0 when it is a result.
func errorCode(answer map[string]any) int {
	details, _ := answer["error"].(map[string]any)
	code, _ := details["code"].(float64)
	return int(code)
}

// A server before 2026-07-28 may write requests on a stream as fast as it
// likes, and each would hold a handler and an answering POST for up to 30
// seconds. Only maxServerRequestsInFlight are served at once; one past them
// is answered at once with an internal error, which the server may retry,
// and the stream reads on.
func TestStreamableHTTP_ServerRequestsPastTheBoundAreRefused(t *testing.T) {
	const sent = maxServerRequestsInFlight + 4
	calls := make([]string, sent)
	for i := range calls {
		calls[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, 1001+i)
	}

	// Given a server that writes more requests than the bound on one stream,
	// and handlers that stay busy until released, as one waiting on a user
	// or a model does.
	end := make(chan struct{})
	refused := make(chan map[string]any, sent)
	answered := make(chan map[string]any, sent)
	server := serverRequestsServer(t, calls, end, func(answer map[string]any) {
		if errorCode(answer) != 0 {
			refused <- answer
			return
		}
		answered <- answer
	}, nil)
	client, err := NewStreamableHTTP(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	started := make(chan struct{}, sent)
	release := make(chan struct{})
	client.SetRequestHandler(func(ctx context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{}`)), nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	// When the client sends the call that the stream answers.
	callDone := callTool(ctx, t, client)

	// Then every request is either served or refused: the bound's worth
	// served, the rest refused with an internal error.
	served := 0
	var refusals []map[string]any
	for served+len(refusals) < sent {
		select {
		case <-started:
			served++
		case answer := <-refused:
			refusals = append(refusals, answer)
		case <-ctx.Done():
			close(release)
			t.Fatalf("of %d server requests %d were served and %d refused before the deadline; want each served or refused while the handlers are busy",
				sent, served, len(refusals))
		}
	}
	if served != maxServerRequestsInFlight || len(refusals) != sent-maxServerRequestsInFlight {
		close(release)
		t.Fatalf("%d server requests served at once and %d refused; want %d served and %d refused",
			served, len(refusals), maxServerRequestsInFlight, sent-maxServerRequestsInFlight)
	}
	for _, answer := range refusals {
		if code := errorCode(answer); code != mcp.INTERNAL_ERROR {
			close(release)
			t.Fatalf("a refused server request was answered with code %d, want %d: %v", code, mcp.INTERNAL_ERROR, answer)
		}
	}

	// And the served ones are answered once their handlers end.
	close(release)
	for range maxServerRequestsInFlight {
		select {
		case <-answered:
		case <-ctx.Done():
			t.Fatal("a served server request was not answered after its handler ended")
		}
	}
	close(end)
	if err := <-callDone; err != nil {
		t.Fatalf("the call failed: %v", err)
	}
}

// The bound never stalls a stream. A handler that holds a slot may send a
// request of its own and wait for its answer, and the server may write a
// request of its own on that answer's stream before the answer (the
// revisions before 2026-07-28 allow requests on any stream). With every slot
// held that way, that request is refused, not waited for, and the answer
// behind it reaches its handler.
//
// The deadline is only the failure side: a reader that waited for a slot
// would wait for the handlers, which wait for it.
func TestStreamableHTTP_HandlersHoldingEverySlotStillGetTheirAnswers(t *testing.T) {
	const held = maxServerRequestsInFlight
	calls := make([]string, held)
	for i := range calls {
		calls[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"sampling/createMessage","params":{}}`, 1001+i)
	}

	// Given a server that asks for samplings until every slot is held, and
	// that answers each tools/list only once all of them have arrived, with
	// a ping written ahead of the answer on its stream.
	end := make(chan struct{})
	var lists atomic.Int32
	allListed := make(chan struct{})
	var pingsRefused atomic.Int32
	sampled := make(chan struct{}, held)
	list := func(w http.ResponseWriter, id any) {
		if lists.Add(1) == held {
			close(allListed)
		}
		<-allListed
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"ping-%v\",\"method\":\"ping\"}\n\n", id)
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%q,\"result\":{\"tools\":[]}}\n\n", id)
		w.(http.Flusher).Flush()
	}
	server := serverRequestsServer(t, calls, end, func(answer map[string]any) {
		switch id, _ := answer["id"].(string); {
		case strings.HasPrefix(id, "ping-") && errorCode(answer) == mcp.INTERNAL_ERROR:
			pingsRefused.Add(1)
		case id == "" && errorCode(answer) == 0:
			sampled <- struct{}{}
		}
	}, list)
	client, err := NewStreamableHTTP(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// And a sampling handler that lists the tools first.
	client.SetRequestHandler(func(ctx context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
		if request.Method == "ping" {
			return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{}`)), nil
		}
		inner := JSONRPCRequest{JSONRPC: "2.0", ID: mcp.NewRequestId("list-" + request.ID.String()), Method: "tools/list"}
		if _, err := client.SendRequest(ctx, inner); err != nil {
			return nil, err
		}
		return NewJSONRPCResultResponse(request.ID, json.RawMessage(`{"role":"assistant","content":{"type":"text","text":"ok"},"model":"m"}`)), nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// When the client sends the call.
	callDone := callTool(ctx, t, client)

	// Then every handler gets its tools/list answer and answers its sampling.
	for i := range held {
		select {
		case <-sampled:
		case <-ctx.Done():
			t.Fatalf("%d of %d handlers holding every slot got their answer; the streams stalled", i, held)
		}
	}
	// And a ping was refused while every slot was held: the first one read
	// is read before any handler can end.
	if pingsRefused.Load() == 0 {
		t.Fatal("no ping was refused, so no stream was read with every slot held")
	}
	close(end)
	if err := <-callDone; err != nil {
		t.Fatalf("the call failed: %v", err)
	}
}
