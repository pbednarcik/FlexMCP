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
// A short one is quoted whole. Characters, not bytes: 64 euro signs are
// quoted whole and 65 cut after the 64th.
func TestARepeatedCursorIsCutInTheError(t *testing.T) {
	long := strings.Repeat("c", 1<<20)
	euros := strings.Repeat("€", 65)
	for _, tt := range []struct {
		name, cursor string
		// first is what the error quotes of a cursor it cuts, its first 64
		// characters; empty for a cursor quoted whole.
		first string
	}{
		{name: "long", cursor: long, first: long[:64]},
		{name: "65 characters", cursor: long[:65], first: long[:64]},
		{name: "64 characters", cursor: long[:64]},
		{name: "short", cursor: "page-2"},
		{name: "64 euro signs", cursor: euros[:64*len("€")]},
		{name: "65 euro signs", cursor: euros, first: euros[:64*len("€")]},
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
				if tt.first == "" {
					if want := strconv.Quote(tt.cursor); !strings.HasSuffix(msg, want) || strings.Contains(msg, "cut") {
						t.Fatalf("the error is %q; want the cursor quoted whole, %s", msg, want)
					}
					return
				}
				quoted := strconv.Quote(tt.first)
				if most := len(quoted) + 190; len(msg) > most {
					t.Fatalf("the error is %d bytes, starting %.120q; want at most %d", len(msg), msg, most)
				}
				if !strings.Contains(msg, quoted) || !strings.Contains(msg, "cut") {
					t.Fatalf("the error is %q; want the first 64 characters quoted and the cut said", msg)
				}
			})
		}
	}
}

// A byte that is not UTF-8 counts as one character, so a cursor of such
// bytes is cut after 64 of them too. A page decoded from JSON carries none,
// as the decoder replaces them, so the cut is held to it directly.
func TestACursorNotInUTF8IsCutInTheError(t *testing.T) {
	invalid := strings.Repeat("\xff", 1<<20)

	got := quotedCursor(mcp.Cursor(invalid))

	quoted := strconv.Quote(invalid[:64])
	if !strings.HasPrefix(got, quoted) || !strings.Contains(got, "cut") || len(got) > len(quoted)+64 {
		t.Fatalf("the cursor is quoted as %d bytes, starting %.120q; want %s and the cut said", len(got), got, quoted)
	}
}
