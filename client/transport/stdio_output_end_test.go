package transport

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// When the server's output ends, done is closed before the handlers of its
// requests are stopped (closeDone), so a handler that ends with them finds
// the transport over and writes nothing to the stdin of a server whose
// output has ended: whether it fails on its context, returns a result after
// the end, or panics after it, and whether the output ended on a line's end,
// inside a line, or after a line with no newline. The order is checked where
// the handlers are stopped, too, so a swap shows with no gap between them.
func TestStdio_NothingIsWrittenAfterTheServersOutputEnds(t *testing.T) {
	for _, tail := range []string{"", `{"jsonrpc":"2.0","id":99,"met`, `{"jsonrpc":"2.0","id":99,"method":"ping"}`} {
		for _, handler := range []string{"fails on its context", "answers after the end", "panics after the end"} {
			t.Run(handler+"/"+strings.ReplaceAll(tail, `"`, "'"), func(t *testing.T) {
				output, server := io.Pipe()
				stdin := &concurrentBuffer{}
				client := NewIO(output, stdin, io.NopCloser(strings.NewReader("")))
				t.Cleanup(func() { _ = client.Close() })
				ended := make(chan struct{})
				var started, running sync.WaitGroup
				// The request on the tail's line is served too; its handler
				// waits for the end like the others but is not counted.
				tailID := mcp.NewRequestId(int64(99)).String()
				client.SetRequestHandler(func(ctx context.Context, request JSONRPCRequest) (*JSONRPCResponse, error) {
					if request.ID.String() != tailID {
						started.Done()
						defer running.Done()
					}
					switch handler {
					case "fails on its context":
						<-ctx.Done()
						return nil, ctx.Err()
					case "answers after the end":
						<-ended
						return NewJSONRPCResultResponse(request.ID, []byte(`{}`)), nil
					default:
						<-ended
						panic("handler broke")
					}
				})
				if err := client.Start(t.Context()); err != nil {
					t.Fatal(err)
				}
				client.ctxMu.Lock()
				stopHandlers := client.stopHandlers
				client.stopHandlers = func() {
					select {
					case <-client.done:
					default:
						t.Error("the handlers were stopped before the transport was over")
					}
					stopHandlers()
				}
				client.ctxMu.Unlock()
				started.Add(3)
				running.Add(3)
				for _, id := range []string{"1", "2", "3"} {
					_, _ = io.WriteString(server, `{"jsonrpc":"2.0","id":`+id+`,"method":"ping"}`+"\n")
				}
				handlersStarted := make(chan struct{})
				go func() {
					started.Wait()
					close(handlersStarted)
				}()
				select {
				case <-handlersStarted:
				case <-time.After(readerHeldTimeout):
					t.Fatal("the handlers never started")
				}
				if tail != "" {
					_, _ = io.WriteString(server, tail)
				}
				_ = server.Close() // the server's output ends
				select {
				case <-client.done:
				case <-time.After(readerHeldTimeout):
					t.Fatal("the transport was not over once the server's output ended")
				}
				time.Sleep(50 * time.Millisecond)
				close(ended)
				returned := make(chan struct{})
				go func() {
					running.Wait()
					close(returned)
				}()
				select {
				case <-returned:
				case <-time.After(readerHeldTimeout):
					t.Fatal("a handler was still running after the server's output ended")
				}
				time.Sleep(200 * time.Millisecond) // an answer would be written by now
				if written := stdin.String(); written != "" {
					t.Errorf("written to stdin after the server's output ended: %q", written)
				}
			})
		}
	}
}
