package client

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pbednarcik/flexmcp/client/transport"
	"github.com/pbednarcik/flexmcp/mcp"
)

// errServerGaveUp is what endlessPages answers once it has served
// serverPageLimit pages: a walk that reaches it never stopped by itself.
var errServerGaveUp = errors.New("the test server stopped after its page limit")

const serverPageLimit = 10 * maxListPages

// endlessPages answers every request of method with page, one item and a
// cursor never sent before, as a hostile server can, until serverPageLimit.
func endlessPages(method, page string, pages *atomic.Int32) func(context.Context, int, transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	return func(_ context.Context, _ int, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		if request.Method == string(mcp.MethodServerDiscover) {
			return resultResponse(request, discoverResult), nil
		}
		if request.Method != method {
			return resultResponse(request, `{}`), nil
		}
		n := pages.Add(1)
		if n > serverPageLimit {
			return nil, errServerGaveUp
		}
		return resultResponse(request, fmt.Sprintf(page, n, n)), nil
	}
}

// drain walks seq to its end and returns the error it ended with.
func drain[T any](seq iter.Seq2[T, error]) error {
	for _, err := range seq {
		if err != nil {
			return err
		}
	}
	return nil
}

// A walk of a list ends by itself: a server that mints a new cursor on every
// page would otherwise make the client request pages, and keep every item,
// until memory or the caller's deadline runs out. Each walk, the List calls
// and the iterators alike, requests maxListPages pages and then fails with
// ErrTooManyListPages.
func TestListWalksStopAtThePageBound(t *testing.T) {
	const (
		tools     = `{"tools":[{"name":"t%d","inputSchema":{"type":"object"}}],"nextCursor":"c%d"}`
		resources = `{"resources":[{"uri":"file:///r%d","name":"r"}],"nextCursor":"c%d"}`
		prompts   = `{"prompts":[{"name":"p%d"}],"nextCursor":"c%d"}`
		templates = `{"resourceTemplates":[{"uriTemplate":"file:///{x}/%d","name":"t"}],"nextCursor":"c%d"}`
		tasks     = `{"tasks":[{"taskId":"t%d","status":"working","createdAt":"2025-01-01T00:00:00Z","lastUpdatedAt":"2025-01-01T00:00:00Z","ttl":null}],"nextCursor":"c%d"}`
	)
	walks := []struct {
		name, method, page string
		walk               func(context.Context, *Client) error
	}{
		{"ListTools", "tools/list", tools, func(ctx context.Context, c *Client) error {
			_, err := c.ListTools(ctx, mcp.ListToolsRequest{})
			return err
		}},
		{"ListResources", "resources/list", resources, func(ctx context.Context, c *Client) error {
			_, err := c.ListResources(ctx, mcp.ListResourcesRequest{})
			return err
		}},
		{"ListPrompts", "prompts/list", prompts, func(ctx context.Context, c *Client) error {
			_, err := c.ListPrompts(ctx, mcp.ListPromptsRequest{})
			return err
		}},
		{"ListResourceTemplates", "resources/templates/list", templates, func(ctx context.Context, c *Client) error {
			_, err := c.ListResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{})
			return err
		}},
		{"IterTools", "tools/list", tools, func(ctx context.Context, c *Client) error {
			return drain(c.IterTools(ctx, mcp.ListToolsRequest{}))
		}},
		{"IterResources", "resources/list", resources, func(ctx context.Context, c *Client) error {
			return drain(c.IterResources(ctx, mcp.ListResourcesRequest{}))
		}},
		{"IterPrompts", "prompts/list", prompts, func(ctx context.Context, c *Client) error {
			return drain(c.IterPrompts(ctx, mcp.ListPromptsRequest{}))
		}},
		{"IterResourceTemplates", "resources/templates/list", templates, func(ctx context.Context, c *Client) error {
			return drain(c.IterResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{}))
		}},
	}
	for _, w := range walks {
		t.Run(w.name, func(t *testing.T) {
			// Given a server that never stops paging.
			var pages atomic.Int32
			c := connectScripted(t, &scriptedTransport{respond: endlessPages(w.method, w.page, &pages)})

			// When the client walks the list.
			err := w.walk(t.Context(), c)

			// Then the walk stopped itself at the bound.
			if !errors.Is(err, ErrTooManyListPages) || pages.Load() != maxListPages {
				t.Fatalf("%s requested %d pages and ended with %v; want %d pages and ErrTooManyListPages",
					w.name, pages.Load(), err, maxListPages)
			}
		})
	}

	// The 2025-11-25 task list, on a connection of that era, too.
	t.Run("ListTasks", func(t *testing.T) {
		var pages atomic.Int32
		c := NewClient(&scriptedTransport{respond: endlessPages(string(mcp.MethodTasksList), tasks, &pages)}, WithSession())

		_, err := c.ListTasks(t.Context(), mcp.ListTasksRequest{})

		if !errors.Is(err, ErrTooManyListPages) || pages.Load() != maxListPages {
			t.Fatalf("ListTasks requested %d pages and ended with %v; want %d pages and ErrTooManyListPages",
				pages.Load(), err, maxListPages)
		}
	})
}

// A walk keeps the cursors it followed, to refuse a repeated one, and a
// cursor is the server's opaque string, as long as a message may be. A
// caller that reads each page of an iterator and lets it go must not hold
// every cursor the server sent: 48 pages with 1 MiB cursors keep under
// 8 MiB alive. The heap after a collection is the measure, since what is
// held is the property; the margin is six times.
func TestAnIteratorKeepsNoCursorItFollowed(t *testing.T) {
	const pagesToRead = 48
	const cursorBytes = 1 << 20
	filler := strings.Repeat("x", cursorBytes)
	var pages atomic.Int32
	tr := &scriptedTransport{respond: modernScript(func(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
		n := pages.Add(1)
		return resultResponse(request, fmt.Sprintf(`{"tools":[{"name":"t%d","inputSchema":{"type":"object"}}],"nextCursor":"%d%s"}`, n, n, filler)), nil
	})}
	c := connectScripted(t, tr)

	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	var start, end uint64
	read := 0
	for _, err := range c.IterTools(t.Context(), mcp.ListToolsRequest{}) {
		if err != nil {
			t.Fatal(err)
		}
		read++
		if read == 2 {
			start = heap()
		}
		if read == pagesToRead {
			end = heap()
			break
		}
	}
	if grown := int64(end) - int64(start); grown > 8<<20 {
		t.Fatalf("after %d pages with %d-byte cursors the heap grew by %.1f MiB while the caller kept nothing; want under 8 MiB",
			pagesToRead, cursorBytes, float64(grown)/(1<<20))
	}
}
