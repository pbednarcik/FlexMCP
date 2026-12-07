package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/pbednarcik/flexmcp/mcp"
)

// Protocol version 2026-07-28 removed protocol-level sessions from the
// Streamable HTTP transport (SEP-2567, SEP-2575), and this server serves both
// eras without them: it ignores Mcp-Session-Id and never mints or echoes one,
// answers GET and DELETE with 405, and opens no resumable stream. This file
// holds what the modern era adds on top: the era detection, the checks a
// modern POST must pass before it is dispatched (a Last-Event-ID is refused,
// the version in the header and in _meta must agree and be served; Mcp-Method
// and Mcp-Name, SEP-2243, are checked at dispatch), and the HTTP status a
// JSON-RPC error maps to. The era is decided per request, so both are served
// on the same endpoint.

// WithStreamableHTTPProtocolVersions restricts the protocol versions this
// transport advertises through server/discover.
//
// By default every version this SDK implements is advertised, including the
// stateless 2026-07-28 core. Restricting the list is for a deployment that
// wants its clients on one revision, or cannot yet serve the newest one.
//
// Passing no versions restores the default.
func WithStreamableHTTPProtocolVersions(versions ...string) StreamableHTTPOption {
	return func(s *StreamableHTTPServer) {
		if len(versions) == 0 {
			s.protocolVersions = nil
			return
		}
		s.protocolVersions = slices.Clone(versions)
	}
}

// SupportsProtocolVersion reports whether this transport can serve the given
// protocol version. It implements [ProtocolVersionSupporter].
func (s *StreamableHTTPServer) SupportsProtocolVersion(version string) bool {
	if !mcp.IsValidProtocolVersion(version) {
		return false
	}
	if len(s.protocolVersions) == 0 {
		return true
	}
	return slices.Contains(s.protocolVersions, version)
}

// supportedProtocolVersions returns the versions this transport advertises,
// newest first.
func (s *StreamableHTTPServer) supportedProtocolVersions() []string {
	return FilterSupportedVersions(s)
}

// requestEra describes which protocol era an incoming HTTP request belongs to.
type requestEra struct {
	// modern reports whether the request declared protocol version 2026-07-28
	// or later, or named in _meta a version this SDK does not know.
	modern bool
	// metaVersion is the version declared in the body's _meta, if any.
	metaVersion string
	// headerVersion is the value of the Mcp-Protocol-Version header, if any.
	headerVersion string
}

// detectRequestEra determines the protocol era of a POST request from the
// version declared in the body's _meta and in the Mcp-Protocol-Version header.
//
// A request is modern when either source names 2026-07-28 or later, or its
// _meta names a version this SDK does not know; naming it in only one of the
// two is a header mismatch, reported separately by
// [StreamableHTTPServer.validateModernRequest].
func detectRequestEra(header http.Header, body []byte) requestEra {
	// Only the version is read, typed, so no generic _meta map is built for
	// a decision that needs one string. The tag spells mcp.MetaKeyProtocolVersion.
	var wrapper struct {
		Params struct {
			Meta struct {
				ProtocolVersion string `json:"io.modelcontextprotocol/protocolVersion,case:strict"`
			} `json:"_meta"`
		} `json:"params"`
	}
	var metaVersion string
	if json.Unmarshal(body, &wrapper) == nil {
		metaVersion = wrapper.Params.Meta.ProtocolVersion
	}
	return eraOf(header.Get(mcp.HeaderProtocolVersion), metaVersion)
}

// eraOf is [detectRequestEra] for versions already read: from the
// Mcp-Protocol-Version header and from the body's _meta. A header that is no
// date makes no request modern: the legacy path answers it as a version this
// server does not implement (-32022).
func eraOf(headerVersion, metaVersion string) requestEra {
	return requestEra{
		headerVersion: headerVersion,
		metaVersion:   metaVersion,
		modern:        readsAsModern(metaVersion) || mcp.IsModernProtocol(headerVersion),
	}
}

// validateModernRequest applies the transport-level validation that protocol
// version 2026-07-28 requires of a POST request. It writes an error response
// and returns false when the request must be rejected.
func (s *StreamableHTTPServer) validateModernRequest(
	w HTTPResponseWriter,
	r *HTTPRequest,
	era requestEra,
	id any,
) bool {
	// Streams are no longer resumable, so Last-Event-ID has no meaning on a
	// POST and its presence signals a confused client.
	if r.header().Get(headerKeyLastEventID) != "" {
		s.writeJSONRPCErrorStatus(w, id, mcp.HEADER_MISMATCH,
			"Last-Event-ID is not supported in protocol version "+mcp.ProtocolVersion20260728+
				": streams are not resumable, re-issue the request with a new ID",
			http.StatusBadRequest)
		return false
	}

	// Over HTTP, the protocol version must be stated in both the header and
	// the body, and the two must agree.
	if era.headerVersion == "" {
		s.writeJSONRPCErrorStatus(w, id, mcp.HEADER_MISMATCH,
			mcp.HeaderProtocolVersion+" header is required for requests carrying "+mcp.MetaKeyProtocolVersion,
			http.StatusBadRequest)
		return false
	}
	if era.metaVersion == "" {
		s.writeJSONRPCErrorStatus(w, id, mcp.INVALID_PARAMS,
			"missing or invalid _meta field "+mcp.MetaKeyProtocolVersion,
			http.StatusBadRequest)
		return false
	}
	if era.headerVersion != era.metaVersion {
		s.writeJSONRPCErrorStatus(w, id, mcp.HEADER_MISMATCH,
			mcp.HeaderProtocolVersion+" header "+era.headerVersion+" does not match request "+
				mcp.MetaKeyProtocolVersion+" "+era.metaVersion,
			http.StatusBadRequest)
		return false
	}

	// Reject versions this transport has been configured not to serve, telling
	// the client what it can use instead so it can negotiate down.
	if !s.SupportsProtocolVersion(era.metaVersion) {
		response := mcp.UnsupportedProtocolVersionError{
			Version:   era.metaVersion,
			Supported: s.supportedProtocolVersions(),
		}.JSONRPCError()
		response.ID = mcp.NewRequestId(id)
		s.writeJSONRPCMessage(w, response, http.StatusBadRequest)
		return false
	}

	return true
}

// httpStatusForJSONRPCError maps a JSON-RPC error code to the HTTP status
// protocol version 2026-07-28 prescribes for it.
func httpStatusForJSONRPCError(code int) int {
	switch code {
	case mcp.METHOD_NOT_FOUND:
		return http.StatusNotFound
	case mcp.HEADER_MISMATCH,
		mcp.MISSING_REQUIRED_CLIENT_CAPABILITY,
		mcp.UNSUPPORTED_PROTOCOL_VERSION,
		mcp.INVALID_REQUEST,
		mcp.INVALID_PARAMS,
		mcp.PARSE_ERROR:
		return http.StatusBadRequest
	default:
		return http.StatusOK
	}
}

// writeJSONRPCErrorStatus writes a JSON-RPC error response with an explicit
// HTTP status code.
func (s *StreamableHTTPServer) writeJSONRPCErrorStatus(
	w HTTPResponseWriter,
	id any,
	code int,
	message string,
	status int,
) {
	response := mcp.JSONRPCError{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      mcp.NewRequestId(id),
		Error: mcp.JSONRPCErrorDetails{
			Code:    code,
			Message: message,
		},
	}
	s.writeJSONRPCMessage(w, response, status)
}

// writeJSONRPCMessage writes a JSON-RPC message with an explicit HTTP status
// code.
func (s *StreamableHTTPServer) writeJSONRPCMessage(w HTTPResponseWriter, message any, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(message); err != nil {
		s.logger.Error("Failed to write JSON-RPC message", "err", err)
	}
}

// rejectUnsupportedProtocolVersion answers 400 Bad Request with an
// UnsupportedProtocolVersionError body naming the versions this transport
// serves when a request's Mcp-Protocol-Version header names one it does not,
// whichever era it sorts into and whatever the verb, and reports whether it
// did (Transports.md row 28). id is the request's id when the body had one.
// A missing header is accepted, as clients on 2025-03-26 do not send it. A
// modern POST is checked by [StreamableHTTPServer.validateModernRequest]
// instead, which also checks the body's version.
func (s *StreamableHTTPServer) rejectUnsupportedProtocolVersion(w HTTPResponseWriter, version string, id any) bool {
	if version == "" || s.SupportsProtocolVersion(version) {
		return false
	}
	response := mcp.UnsupportedProtocolVersionError{
		Version:   version,
		Supported: s.supportedProtocolVersions(),
	}.JSONRPCError()
	response.ID = mcp.NewRequestId(id)
	s.writeJSONRPCMessage(w, response, http.StatusBadRequest)
	return true
}

// isCalendarDate reports whether version is spelled as a protocol version
// is, an ISO-8601 calendar date (YYYY-MM-DD) that exists.
func isCalendarDate(version string) bool {
	if len(version) != len(time.DateOnly) {
		return false
	}
	_, err := time.Parse(time.DateOnly, version)
	return err == nil
}
