package client

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/pbednarcik/flexmcp/mcp"
)

// A repeated cursor is named in the error, but a server picks its length, up
// to the size of a message: past 64 characters the error quotes the first 64
// and says the cursor was cut, so a long cursor does not make a long error.
// A short one is quoted whole.
func TestARepeatedCursorIsCutInTheError(t *testing.T) {
	long := strings.Repeat("c", 1<<20)
	for _, tt := range []struct {
		name, cursor string
		cut          bool
	}{
		{name: "long", cursor: long, cut: true},
		{name: "65 characters", cursor: long[:65], cut: true},
		{name: "64 characters", cursor: long[:64]},
		{name: "short", cursor: "page-2"},
	} {
		page, err := json.Marshal(map[string]string{"nextCursor": tt.cursor})
		if err != nil {
			t.Fatal(err)
		}
		lists := map[string]struct {
			target error
			list   func(t *testing.T) error
		}{
			"tools/list": {ErrRepeatedListCursor, func(t *testing.T) error {
				tr := &scriptedPageTransport{method: "tools/list", pages: []json.RawMessage{page, page}}
				_, err := NewClient(tr, WithSession()).ListTools(t.Context(), mcp.ListToolsRequest{})
				return err
			}},
			"tasks/list": {ErrRepeatedTaskListCursor, func(t *testing.T) error {
				tr := newListTasksPageTransport([]mcp.ListTasksResult{
					{Tasks: []mcp.Task{{TaskId: "t1"}}, NextCursor: cursor(tt.cursor)},
					{Tasks: []mcp.Task{{TaskId: "t2"}}, NextCursor: cursor(tt.cursor)},
				})
				_, err := NewClient(tr, WithSession()).ListTasks(t.Context(), mcp.ListTasksRequest{})
				return err
			}},
		}
		for method, l := range lists {
			t.Run(method+" "+tt.name, func(t *testing.T) {
				err := l.list(t)

				if !errors.Is(err, l.target) {
					t.Fatalf("the walk ended with %.200v; want %v", err, l.target)
				}
				msg := err.Error()
				if !tt.cut {
					if want := strconv.Quote(tt.cursor); !strings.HasSuffix(msg, want) || strings.Contains(msg, "cut") {
						t.Fatalf("the error is %q; want the cursor quoted whole, %s", msg, want)
					}
					return
				}
				if len(msg) > 256 {
					t.Fatalf("the error is %d bytes, starting %.120q; want at most 256", len(msg), msg)
				}
				if !strings.Contains(msg, strconv.Quote(tt.cursor[:64])) || !strings.Contains(msg, "cut") {
					t.Fatalf("the error is %q; want the first 64 characters quoted and the cut said", msg)
				}
			})
		}
	}
}
