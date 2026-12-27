package gomcp

import (
	"errors"
	"strconv"
)

// Published MCP protocol versions this server can speak. Newest first —
// server/discover advertises them in this order so clients can pick the
// highest mutually supported revision.
const (
	ProtocolVersion20260728 = "2026-07-28"
	ProtocolVersion20251125 = "2025-11-25"
	ProtocolVersion20250618 = "2025-06-18"
	ProtocolVersion20250326 = "2025-03-26"
	ProtocolVersion20241105 = "2024-11-05"
)

// DefaultProtocolVersion is the MCP protocol version this server speaks
// when the client does not request a specific revision.
const DefaultProtocolVersion = ProtocolVersion20260728

// LatestLegacyProtocolVersion is the newest revision that still has the
// initialize handshake. 2026-07-28 removed it, so initialize never
// negotiates anything newer than this.
const LatestLegacyProtocolVersion = ProtocolVersion20251125

// SupportedProtocolVersions is the set of protocol revisions this server
// can negotiate. 2026-07-28 is the current spec; older dates remain so
// existing clients that still send initialize keep working.
var SupportedProtocolVersions = []string{
	ProtocolVersion20260728,
	ProtocolVersion20251125,
	ProtocolVersion20250618,
	ProtocolVersion20250326,
	ProtocolVersion20241105,
}

// JSON-RPC / MCP application error codes.
const (
	// ErrCodeParse is JSON-RPC -32700 (broken JSON).
	ErrCodeParse = -32700
	// ErrCodeInvalidRequest is JSON-RPC -32600.
	ErrCodeInvalidRequest = -32600
	// ErrCodeMethodNotFound is JSON-RPC -32601.
	ErrCodeMethodNotFound = -32601
	// ErrCodeInvalidParams is JSON-RPC -32602.
	ErrCodeInvalidParams = -32602
	// ErrCodeInternal is JSON-RPC -32603.
	ErrCodeInternal = -32603
	// ErrCodeApplication is an implementation-defined server error.
	ErrCodeApplication = -32000
	// ErrCodeHeaderMismatch is MCP -32020 (SEP-2243): an MCP HTTP header is
	// missing, malformed, or disagrees with the request body.
	ErrCodeHeaderMismatch = -32020
	// ErrCodeUnsupportedProtocolVersion is MCP -32022 (SEP-2575).
	ErrCodeUnsupportedProtocolVersion = -32022
)

// DefaultListTTLMs is the cache freshness hint (SEP-2549) advertised on
// list and discover results when Server.ListTTLMs is unset.
const DefaultListTTLMs int64 = 60_000

// Reserved per-request _meta keys (SEP-2575).
const (
	metaKeyProtocolVersion    = "io.modelcontextprotocol/protocolVersion"
	metaKeyClientInfo         = "io.modelcontextprotocol/clientInfo"
	metaKeyClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
)

const (
	resultTypeComplete = "complete"
	cacheScopePublic   = "public"
	cacheScopePrivate  = "private"
)

// isSupportedProtocolVersion reports whether v is one of the revisions
// this server can speak.
func isSupportedProtocolVersion(v string) bool {
	for _, s := range SupportedProtocolVersions {
		if s == v {
			return true
		}
	}
	return false
}

// negotiateProtocolVersion picks the version the server will use for a
// legacy initialize handshake. A supported legacy version is echoed so
// older clients keep seeing the revision they asked for. Anything else
// (empty, unknown, or 2026-07-28, which has no handshake) falls back to the
// server's configured version, or to LatestLegacyProtocolVersion when that
// is itself 2026-07-28.
func negotiateProtocolVersion(requested, fallback string) string {
	if isSupportedProtocolVersion(requested) && requested != ProtocolVersion20260728 {
		return requested
	}
	if fallback != "" && fallback != ProtocolVersion20260728 {
		return fallback
	}
	return LatestLegacyProtocolVersion
}

// paginate returns items[start:end] and an opaque next cursor. pageSize
// <= 0 means "return the rest" (the historical one-shot list). An empty
// or missing cursor starts at 0. A cursor that is not a decimal offset
// in [0, len(items)] is rejected.
func paginate[T any](items []T, cursor string, pageSize int) (page []T, next string, err error) {
	start := 0
	if cursor != "" {
		n, perr := strconv.Atoi(cursor)
		if perr != nil || n < 0 || n > len(items) {
			return nil, "", errInvalidCursor
		}
		start = n
	}
	rest := len(items) - start
	if pageSize <= 0 || pageSize >= rest {
		return items[start:], "", nil
	}
	end := start + pageSize
	return items[start:end], strconv.Itoa(end), nil
}

var errInvalidCursor = errors.New("invalid cursor")
