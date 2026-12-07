package client

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/pbednarcik/flexmcp/mcp"
)

// ListResourcesByPage manually list resources by page.
func (c *Client) ListResourcesByPage(
	ctx context.Context,
	request mcp.ListResourcesRequest,
) (*mcp.ListResourcesResult, error) {
	result, err := listByPage[mcp.ListResourcesResult](ctx, c, request.PaginatedRequest, request.Header, string(mcp.MethodResourcesList))
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ErrRepeatedListCursor is returned when a paginated list repeats a cursor
// that was already requested. Following it would request the same page again.
var ErrRepeatedListCursor = errors.New("list cursor did not advance")

// ErrTooManyListPages is returned when a walk of a paginated list has
// requested a thousand pages and the server still names a next one.
var ErrTooManyListPages = errors.New("list has too many pages")

// maxListPages bounds the pages one walk of a list requests: a server that
// mints a new cursor on every page would otherwise be followed until memory
// or the caller's deadline runs out.
const maxListPages = 1000

// cursorSet is the cursors a walk has requested, kept by digest: a cursor is
// the server's opaque string, as long as a message may be. followed counts
// the cursors the walk followed, so the pages it requested are one more.
type cursorSet struct {
	digests  map[[sha256.Size]byte]struct{}
	followed int
}

// noteListCursor records next before it is requested. A cursor already in
// seen means the server did not advance; a walk that has requested
// maxListPages pages stops.
func noteListCursor(seen *cursorSet, next mcp.Cursor) error {
	key := sha256.Sum256([]byte(next))
	if _, dup := seen.digests[key]; dup {
		return fmt.Errorf("%w: %s", ErrRepeatedListCursor, quotedCursor(next))
	}
	if seen.followed+1 >= maxListPages {
		return fmt.Errorf("%w: %d requested", ErrTooManyListPages, maxListPages)
	}
	seen.digests[key] = struct{}{}
	seen.followed++
	return nil
}

// maxQuotedCursor is the most characters of a cursor an error quotes.
const maxQuotedCursor = 64

// quotedCursor is cursor quoted for an error: its first maxQuotedCursor
// characters, saying it was cut, as a server picks its length, up to the size
// of a message.
func quotedCursor(cursor mcp.Cursor) string {
	s := string(cursor)
	if len(s) <= maxQuotedCursor || utf8.RuneCountInString(s) <= maxQuotedCursor {
		return strconv.Quote(s)
	}
	return fmt.Sprintf("%.*q (cut from %d bytes)", maxQuotedCursor, s, len(s))
}

// seenCursors starts the set of cursors a walk has requested: the caller's
// own, when it gave one.
func seenCursors(start *mcp.Cursor) *cursorSet {
	seen := &cursorSet{digests: map[[sha256.Size]byte]struct{}{}}
	if start != nil {
		seen.digests[sha256.Sum256([]byte(*start))] = struct{}{}
	}
	return seen
}

// ListResources lists all resources by following paginated responses.
func (c *Client) ListResources(
	ctx context.Context,
	request mcp.ListResourcesRequest,
) (*mcp.ListResourcesResult, error) {
	seen := seenCursors(request.Params.Cursor)
	result, err := c.ListResourcesByPage(ctx, request)
	if err != nil {
		return nil, err
	}
	for result.NextCursor != nil {
		if err := noteListCursor(seen, *result.NextCursor); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			request.Params.Cursor = result.NextCursor
			newPageRes, err := c.ListResourcesByPage(ctx, request)
			if err != nil {
				return nil, err
			}
			result.Resources = append(result.Resources, newPageRes.Resources...)
			result.NextCursor = newPageRes.NextCursor
		}
	}
	return result, nil
}

// ListResourceTemplatesByPage manually lists resource templates by page.
func (c *Client) ListResourceTemplatesByPage(
	ctx context.Context,
	request mcp.ListResourceTemplatesRequest,
) (*mcp.ListResourceTemplatesResult, error) {
	result, err := listByPage[mcp.ListResourceTemplatesResult](ctx, c, request.PaginatedRequest, request.Header, string(mcp.MethodResourcesTemplatesList))
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ListResourceTemplates lists all resource templates by following paginated responses.
func (c *Client) ListResourceTemplates(
	ctx context.Context,
	request mcp.ListResourceTemplatesRequest,
) (*mcp.ListResourceTemplatesResult, error) {
	seen := seenCursors(request.Params.Cursor)
	result, err := c.ListResourceTemplatesByPage(ctx, request)
	if err != nil {
		return nil, err
	}
	for result.NextCursor != nil {
		if err := noteListCursor(seen, *result.NextCursor); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			request.Params.Cursor = result.NextCursor
			newPageRes, err := c.ListResourceTemplatesByPage(ctx, request)
			if err != nil {
				return nil, err
			}
			result.ResourceTemplates = append(result.ResourceTemplates, newPageRes.ResourceTemplates...)
			result.NextCursor = newPageRes.NextCursor
		}
	}
	return result, nil
}

// ListPromptsByPage manually lists prompts by page.
func (c *Client) ListPromptsByPage(
	ctx context.Context,
	request mcp.ListPromptsRequest,
) (*mcp.ListPromptsResult, error) {
	result, err := listByPage[mcp.ListPromptsResult](ctx, c, request.PaginatedRequest, request.Header, string(mcp.MethodPromptsList))
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ListPrompts lists all prompts by following paginated responses.
func (c *Client) ListPrompts(
	ctx context.Context,
	request mcp.ListPromptsRequest,
) (*mcp.ListPromptsResult, error) {
	seen := seenCursors(request.Params.Cursor)
	result, err := c.ListPromptsByPage(ctx, request)
	if err != nil {
		return nil, err
	}
	for result.NextCursor != nil {
		if err := noteListCursor(seen, *result.NextCursor); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			request.Params.Cursor = result.NextCursor
			newPageRes, err := c.ListPromptsByPage(ctx, request)
			if err != nil {
				return nil, err
			}
			result.Prompts = append(result.Prompts, newPageRes.Prompts...)
			result.NextCursor = newPageRes.NextCursor
		}
	}
	return result, nil
}

// ListToolsByPage manually lists tools by page.
func (c *Client) ListToolsByPage(
	ctx context.Context,
	request mcp.ListToolsRequest,
) (*mcp.ListToolsResult, error) {
	result, err := c.listToolsPage(ctx, request)
	if err != nil {
		return nil, err
	}
	// Cache the definitions so that tools/call requests can mirror
	// x-mcp-header annotated parameters into HTTP headers (SEP-2243). The
	// caller holds this page and may call its tools before any walk ends.
	c.rememberTools(result.Tools)
	return result, nil
}

// listToolsPage requests one page of tools/list, without the tools whose
// x-mcp-header annotations are invalid. It adds none of the page's tools to
// the cache; a tool it excludes is forgotten.
func (c *Client) listToolsPage(
	ctx context.Context,
	request mcp.ListToolsRequest,
) (*mcp.ListToolsResult, error) {
	result, err := listByPage[mcp.ListToolsResult](ctx, c, request.PaginatedRequest, request.Header, string(mcp.MethodToolsList))
	if err != nil {
		return nil, err
	}
	result.Tools = c.withoutInvalidHeaderTools(ctx, result.Tools)
	return result, nil
}

// ListTools lists all tools by following paginated responses. Only a walk
// that reaches the last page changes the tool cache: a walk from the first
// page replaces it, one from a caller's cursor merges its tools in. A walk
// that fails or is cancelled keeps none of its pages; the tools it excludes
// for invalid x-mcp-header annotations are still forgotten.
func (c *Client) ListTools(
	ctx context.Context,
	request mcp.ListToolsRequest,
) (*mcp.ListToolsResult, error) {
	seen := seenCursors(request.Params.Cursor)
	whole := request.Params.Cursor == nil
	result, err := c.listToolsPage(ctx, request)
	if err != nil {
		return nil, err
	}
	for result.NextCursor != nil {
		if err := noteListCursor(seen, *result.NextCursor); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			request.Params.Cursor = result.NextCursor
			newPageRes, err := c.listToolsPage(ctx, request)
			if err != nil {
				return nil, err
			}
			result.Tools = append(result.Tools, newPageRes.Tools...)
			result.NextCursor = newPageRes.NextCursor
		}
	}
	// A walk from the first page is the server's whole list: the cache
	// becomes it, and a tool the server stopped listing is forgotten. A walk
	// from a caller's cursor is part of the list; its tools merge in.
	if whole {
		c.replaceTools(result.Tools)
	} else {
		c.rememberTools(result.Tools)
	}
	return result, nil
}

func listByPage[T any](
	ctx context.Context,
	client *Client,
	request mcp.PaginatedRequest,
	header http.Header,
	method string,
) (*T, error) {
	response, err := client.sendRequest(ctx, method, request.Params, outboundHeader(header, request.Method))
	if err != nil {
		return nil, err
	}
	var result T
	if err := json.Unmarshal(*response, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	if metadata, ok := any(&result).(mcp.ResultMetadata); ok {
		if err := client.checkResultType(metadata.GetResultType()); err != nil {
			return nil, err
		}
	}
	return &result, nil
}
