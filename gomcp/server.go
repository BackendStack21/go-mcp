// Package gomcp provides a zero-dependency Model Context Protocol (MCP) server
// framework for Go. Communicate with AI clients over stdio using JSON-RPC 2.0.
//
// Quick start:
//
//	srv := gomcp.NewServer("my-server", "1.0.0")
//	srv.AddTool(gomcp.Tool{...})
//	srv.Run() // blocks on stdio
package gomcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// DefaultMaxRequestBytes caps a single inbound JSON-RPC message when
// Server.MaxRequestBytes is unset. 10 MiB matches what a typical MCP client
// accepts for a response — requests larger than that are almost certainly
// hostile or malformed, and reading them unboundedly lets one line OOM the
// server process.
const DefaultMaxRequestBytes int64 = 10 << 20

// errMessageTooLarge reports that an inbound line exceeded the configured
// size cap. The rest of the line has already been discarded by readMessage.
var errMessageTooLarge = errors.New("message exceeds maximum size")

// Server is an MCP server that communicates over stdio using JSON-RPC 2.0.
// It handles the MCP handshake and dispatches tools, resources, and prompts
// to registered handlers.
type Server struct {
	name         string
	version      string
	protocolVer  string
	instructions string
	tools        map[string]Tool
	resources    map[string]Resource
	prompts      map[string]Prompt
	initialized  bool
	mu           sync.RWMutex

	// MaxRequestBytes caps one inbound JSON-RPC message (one newline-
	// delimited line). Zero selects DefaultMaxRequestBytes; a negative value
	// disables the cap (not recommended — a single unbounded line can
	// exhaust memory). An oversized message is answered in-band with a
	// -32600 error (id null) and the dispatch loop keeps serving.
	MaxRequestBytes int64

	// HandlerTimeout is a cooperative bound on a single tool, resource,
	// or prompt handler. Zero disables it (historical behavior). The
	// handler's context is cancelled when the deadline hits; a handler
	// that ignores ctx (blocking syscall, busy loop) is not preempted
	// and will still stall the sequential dispatch loop.
	HandlerTimeout time.Duration

	// ListPageSize caps items returned by tools/list, resources/list, and
	// prompts/list. Zero (default) returns the full list in one page —
	// the historical behavior. When set, clients page with the opaque
	// nextCursor from the previous response.
	ListPageSize int

	// ListTTLMs is the cache freshness hint (milliseconds) on list and
	// discover results for 2026-07-28 clients. Zero selects
	// DefaultListTTLMs (60s). A negative value sends ttlMs: 0 (always stale).
	ListTTLMs int64

	// ReadTTLMs is the cache freshness hint on resources/read for
	// 2026-07-28 clients. Zero (default) means immediately stale —
	// resource content is often dynamic.
	ReadTTLMs int64

	// CacheScope is the SEP-2549 cache scope advertised on cacheable
	// 2026-07-28 results: "public" lets shared caches reuse a result across
	// users, "private" does not. Empty selects "public", or "private" once
	// HTTP authentication is configured, since results may then be
	// caller-specific. Any other value is treated as "private".
	CacheScope string

	// authToken, when set, is the exact Bearer token required by the
	// HTTP transport. See SetAuthToken.
	authToken string

	// allowedOrigins, when non-empty, is the Origin allowlist enforced
	// by the HTTP transport. See SetAllowedOrigins.
	allowedOrigins []string

	// authFunc, when set, replaces the static token check. See SetAuthFunc.
	authFunc func(r *http.Request) bool

	// resourceMetadataURL is advertised in 401 challenges. See SetResourceMetadataURL.
	resourceMetadataURL string

	// protectedResourceMeta is the pre-encoded RFC 9728 document served at
	// the well-known path. See SetProtectedResourceMetadata.
	protectedResourceMeta []byte
}

// NewServer creates a new MCP server with the given name and version.
// These are reported to the client during the initialize handshake and
// on 2026-07-28 result _meta.
func NewServer(name, version string) *Server {
	return &Server{
		name:        name,
		version:     version,
		protocolVer: DefaultProtocolVersion,
		tools:       make(map[string]Tool),
		resources:   make(map[string]Resource),
		prompts:     make(map[string]Prompt),
	}
}

// SetProtocolVersion overrides the version initialize falls back to when a
// client does not request a supported legacy revision. The default is
// LatestLegacyProtocolVersion, and 2026-07-28 selects it too: that revision
// has no initialize handshake to negotiate.
func (s *Server) SetProtocolVersion(v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.protocolVer = v
}

// SetInstructions sets optional natural-language guidance returned by
// initialize and server/discover. Use it to tell the model how to use
// this server effectively.
func (s *Server) SetInstructions(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.instructions = text
}

// SetAuthToken requires HTTP transport clients to present this exact token
// as `Authorization: Bearer <token>`. Requests without valid credentials
// get 401 with a Bearer WWW-Authenticate challenge. Empty (default) allows
// anonymous access, limited by Host and Origin checks (see
// Handler).
// Stdio transport is unaffected (trust comes from the
// user launching the process).
func (s *Server) SetAuthToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authToken = token
}

// SetAuthFunc installs a custom HTTP authenticator checked on every request.
// When set it takes precedence over SetAuthToken (the token is not
// consulted); returning false yields 401 with a Bearer challenge. nil
// restores the default (static token, or none).
//
// Setting fn also turns off the Host check that protects open loopback
// servers (see Handler), though not the Origin check, so it must demand a
// credential that a web page cannot supply. Under DNS rebinding a hostile
// page's request comes from the user's own machine: never accept one because
// of its address.
func (s *Server) SetAuthFunc(fn func(r *http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authFunc = fn
}

// SetResourceMetadataURL adds a resource_metadata parameter (RFC 9728) to
// every 401 WWW-Authenticate challenge. Empty restores the plain challenge.
func (s *Server) SetResourceMetadataURL(url string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resourceMetadataURL = url
}

// SetProtectedResourceMetadata makes the HTTP handler serve meta as JSON on
// GET /.well-known/oauth-protected-resource (RFC 9728), without
// authentication. Nil (default) disables the endpoint.
func (s *Server) SetProtectedResourceMetadata(meta map[string]any) {
	// Encoding at set time snapshots the document, nested values included.
	var enc []byte
	if meta != nil {
		enc, _ = json.Marshal(meta) // unencodable metadata leaves the endpoint disabled
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.protectedResourceMeta = enc
}

// SetAllowedOrigins restricts which Origins browser-based HTTP clients may
// come from (DNS-rebinding and CSRF defense, per the 2025-11-25 spec
// guidance). Requests with an Origin not on the list get 403. Requests
// without an Origin header (non-browser clients) are always allowed.
// This is not authentication. Entries must match exactly, without wildcards or
// a trailing slash. List https origins, and never "null", which any page can
// produce. No CORS headers are sent: wrap Handler for pages on other origins.
// With an empty list (default) there is no allowlist. Unless a static token is
// in use, the server then still refuses origins typical of DNS rebinding and,
// over loopback without SetAuthFunc, foreign Hosts (see Handler).
func (s *Server) SetAllowedOrigins(origins []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowedOrigins = append([]string(nil), origins...)
}

// AddTool registers a tool with the server. Tools are callable functions
// that the AI client can invoke with arguments. Safe to call concurrently
// with request handling.
//
// A nil InputSchema is advertised as "an object with no declared properties".
// An invalid x-mcp-header annotation is reported on stderr and makes the tool
// unavailable to 2026-07-28 HTTP clients, which must refuse it themselves.
func (s *Server) AddTool(tool Tool) {
	if tool.InputSchema == nil {
		tool.InputSchema = InputSchema{}
	}
	tool.InputSchema = normalizeSchema(tool.InputSchema)
	tool.OutputSchema = normalizeSchema(tool.OutputSchema)
	tool.paramHeaders, tool.paramHeadersErr = paramHeadersFromSchema(tool.InputSchema)
	if tool.paramHeadersErr != nil {
		fmt.Fprintf(os.Stderr, "gomcp: tool %q: %v\n", tool.Name, tool.paramHeadersErr)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools[tool.Name] = tool
}

// AddResource registers a resource with the server. Resources are readable
// data sources identified by URI. Safe to call concurrently with request
// handling.
func (s *Server) AddResource(res Resource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resources[res.URI] = res
}

// AddPrompt registers a prompt template with the server. Prompts are
// pre-defined conversation templates. Safe to call concurrently with
// request handling.
func (s *Server) AddPrompt(prompt Prompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prompts[prompt.Name] = prompt
}

// Run starts the MCP server using os.Stdin and os.Stdout. It blocks until
// stdin closes. Errors are returned if reading or writing fails.
func (s *Server) Run() error {
	return s.RunContext(context.Background())
}

// RunContext is Run with a caller-supplied context. Handler invocations
// inherit ctx; cancelling it cancels in-flight handlers. The read loop
// still returns on stdin EOF.
func (s *Server) RunContext(ctx context.Context) error {
	return s.run(ctx, os.Stdin, os.Stdout)
}

// RunWithIO starts the MCP server with custom I/O readers and writers,
// useful for testing with pipes or buffers.
//
// The input is newline-delimited JSON-RPC 2.0 (one message per line, the
// MCP stdio transport framing). A line that fails to parse never kills the
// dispatch loop: it is answered with a JSON-RPC error (-32700 for broken
// JSON, -32600 for well-formed JSON that is not a Request object) and the
// server keeps serving. RunWithIO returns only on clean EOF (nil), a read
// failure on r, or a write failure on w.
func (s *Server) RunWithIO(r io.Reader, w io.Writer) error {
	return s.run(context.Background(), r, w)
}

// RunWithIOContext is RunWithIO with a caller-supplied context. Handler
// invocations inherit ctx.
func (s *Server) RunWithIOContext(ctx context.Context, r io.Reader, w io.Writer) error {
	return s.run(ctx, r, w)
}

func (s *Server) run(ctx context.Context, r io.Reader, w io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	br := bufio.NewReader(r)
	// lineBuf is reused across messages. parseMessage copies what it keeps,
	// so nothing retains a reference to it across iterations.
	var lineBuf []byte

	s.mu.RLock()
	maxReq := s.MaxRequestBytes
	s.mu.RUnlock()
	if maxReq == 0 {
		maxReq = DefaultMaxRequestBytes
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		var resp any
		line, err := readMessage(br, lineBuf, maxReq)
		switch {
		case err == io.EOF:
			return nil
		case errors.Is(err, errMessageTooLarge):
			// Bad input never kills the loop: answer in-band and keep
			// serving. The oversized line is unparseable by definition,
			// so the response carries a null id.
			resp = tooLargeError(maxReq)
		case err != nil:
			return fmt.Errorf("read error: %w", err)
		default:
			lineBuf = line[:0] // reclaim capacity for the next iteration
			msg := bytes.TrimSpace(line)
			if len(msg) == 0 {
				continue // blank separator line
			}
			resp = s.handleMessage(ctx, msg)
		}
		if resp == nil {
			continue
		}
		if _, err := w.Write(append(encodeResponse(resp), '\n')); err != nil {
			return fmt.Errorf("write response: %w", err)
		}
	}
}

// handleMessage serves one inbound message and returns the response to send,
// or nil when the message must not be answered.
func (s *Server) handleMessage(ctx context.Context, msg []byte) any {
	req, perr := parseMessage(msg)
	if perr != nil {
		return perr
	}
	if req == nil {
		return nil
	}
	eerr := req.checkEnvelope()
	if req.isNotification() {
		s.handleNotification(req.method)
		return nil
	}
	if eerr != nil {
		return eerr
	}
	return s.dispatch(ctx, req)
}

// dispatch runs one validated request and returns its response: a
// JSONRPCResponse or a *JSONRPCError.
func (s *Server) dispatch(ctx context.Context, req *request) any {
	var result any
	var rerr *JSONRPCError
	switch req.method {
	case "server/discover":
		result = s.handleDiscover()
	case "tools/list":
		result, rerr = s.handleToolsList(req)
	case "tools/call":
		result, rerr = s.handleToolsCall(ctx, req)
	case "resources/list":
		result, rerr = s.handleResourcesList(req)
	case "resources/read":
		result, rerr = s.handleResourcesRead(ctx, req)
	case "resources/templates/list":
		result = s.handleResourceTemplatesList(req)
	case "prompts/list":
		result, rerr = s.handlePromptsList(req)
	case "prompts/get":
		result, rerr = s.handlePromptsGet(ctx, req)
	default:
		// 2026-07-28 removed the handshake, ping, and everything else below.
		if !req.modern {
			result = s.handleLegacy(req)
		}
		if result == nil {
			rerr = NewJSONRPCError(req.respID(), ErrCodeMethodNotFound, "Method not found: "+clip(req.method))
		}
	}
	if rerr != nil {
		return rerr
	}
	return JSONRPCResponse{JSONRPC: "2.0", ID: req.respID(), Result: result}
}

// handleLegacy serves the methods that exist only before 2026-07-28. It
// returns nil for an unknown method.
func (s *Server) handleLegacy(req *request) any {
	switch req.method {
	case "initialize":
		return s.handleInitialize(req)
	case "ping":
		return emptyObject{}
	case "initialized", "notifications/initialized", "notifications/cancelled":
		// A client that attaches an id to a notice is treating it as a
		// request, so answer it rather than leave it hanging. For
		// cancelled, sequential dispatch means the named request has
		// already finished by the time this line is read.
		s.handleNotification(req.method)
		return emptyObject{}
	}
	return nil
}

// encodeResponse marshals a response. A result that cannot be encoded (a
// handler or registration supplied something with no JSON form) becomes an
// internal error instead of taking the server down.
func encodeResponse(resp any) []byte {
	b, err := json.Marshal(resp)
	if err == nil {
		return b
	}
	var id any
	if r, ok := resp.(JSONRPCResponse); ok {
		id = r.ID
	}
	fmt.Fprintf(os.Stderr, "gomcp: cannot encode response: %v\n", err)
	b, _ = json.Marshal(NewJSONRPCError(id, ErrCodeInternal, "Internal error: response could not be encoded"))
	return b
}

func tooLargeError(max int64) *JSONRPCError {
	return NewJSONRPCError(nil, ErrCodeInvalidRequest,
		fmt.Sprintf("Invalid Request: message exceeds maximum size of %d bytes", max))
}

func (s *Server) handleNotification(method string) {
	switch method {
	case "initialized", "notifications/initialized":
		s.mu.Lock()
		s.initialized = true
		s.mu.Unlock()
	}
}

// clip bounds client-supplied text echoed in an error, so that a huge name
// cannot come back as an even bigger response.
func clip(s string) string {
	const max = 200
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "") + "..."
}

func unsupportedVersionError(id any, requested string) *JSONRPCError {
	requested = clip(requested)
	return NewJSONRPCErrorWithData(id, ErrCodeUnsupportedProtocolVersion,
		fmt.Sprintf("Unsupported protocol version: %s", requested),
		map[string]any{
			"supported": SupportedProtocolVersions,
			"requested": requested,
		})
}

// readMessage reads one newline-terminated message from br into buf,
// returning the bytes without the trailing newline. A final message not
// terminated by newline is still returned at EOF; a subsequent call then
// reports io.EOF. Lines longer than the reader's buffer are accumulated up
// to max bytes; beyond that the remainder of the line is discarded
// (constant memory) and errMessageTooLarge is returned, so a hostile
// client cannot exhaust memory with a single oversized line.
func readMessage(br *bufio.Reader, buf []byte, max int64) ([]byte, error) {
	buf = buf[:0]
	for {
		chunk, err := br.ReadSlice('\n')
		if max > 0 && int64(len(buf))+int64(len(chunk)) > max {
			// Discard through the end of this line so the stream stays
			// framed and the next message parses normally.
			for err == bufio.ErrBufferFull {
				_, err = br.ReadSlice('\n')
			}
			return nil, errMessageTooLarge
		}
		buf = append(buf, chunk...)
		switch err {
		case nil:
			return buf, nil
		case bufio.ErrBufferFull:
			continue // line longer than the buffer: keep accumulating
		case io.EOF:
			if len(buf) > 0 {
				return buf, nil
			}
			return nil, io.EOF
		default:
			return nil, err
		}
	}
}

func (s *Server) snapshotInfo() (name, version, proto, instructions string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.name, s.version, s.protocolVer, s.instructions
}

func (s *Server) resultMeta() *resultMeta {
	name, version, _, _ := s.snapshotInfo()
	return &resultMeta{ServerInfo: serverInfo{Name: name, Version: version}}
}

func (s *Server) cacheScope() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	authenticated := s.authFunc != nil || s.authToken != ""
	if s.CacheScope == cacheScopePublic || s.CacheScope == "" && !authenticated {
		return cacheScopePublic
	}
	return cacheScopePrivate
}

func (s *Server) listTTL() int64 {
	s.mu.RLock()
	ttl := s.ListTTLMs
	s.mu.RUnlock()
	if ttl < 0 {
		return 0
	}
	if ttl == 0 {
		return DefaultListTTLMs
	}
	return ttl
}

func (s *Server) readTTL() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.ReadTTLMs < 0 {
		return 0
	}
	return s.ReadTTLMs
}

func (s *Server) listPageSize() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ListPageSize
}

// decorateCacheable fills 2026-07-28 cache / resultType / _meta fields.
// Legacy clients keep the pre-2026 shape (all of these stay empty/nil).
func (s *Server) decorateCacheable(req *request, ttl int64) (resultType string, ttlMs *int64, scope string, meta *resultMeta) {
	if !req.modern {
		return "", nil, "", nil
	}
	t := ttl
	return resultTypeComplete, &t, s.cacheScope(), s.resultMeta()
}

func (s *Server) decorateResult(req *request) (resultType string, meta *resultMeta) {
	if !req.modern {
		return "", nil
	}
	return resultTypeComplete, s.resultMeta()
}

func (s *Server) capabilities() serverCapabilities {
	return serverCapabilities{
		Tools:     emptyObject{},
		Resources: emptyObject{},
		Prompts:   emptyObject{},
	}
}

func (s *Server) handlerContext(parent context.Context, override time.Duration) (context.Context, context.CancelFunc) {
	s.mu.RLock()
	timeout := s.HandlerTimeout
	s.mu.RUnlock()
	if override < 0 {
		timeout = 0
	} else if override > 0 {
		timeout = override
	}
	if timeout > 0 {
		return context.WithTimeout(parent, timeout)
	}
	return context.WithCancel(parent)
}

// handleInitialize responds to the legacy MCP initialize handshake.
// 2026-07-28 removed it; it is kept so existing clients continue to connect.
// The client's protocolVersion is echoed when we support it.
func (s *Server) handleInitialize(req *request) any {
	requested, _ := req.str("protocolVersion") // a malformed version negotiates like an unknown one

	s.mu.Lock()
	defer s.mu.Unlock()
	s.initialized = true
	return initializeResult{
		ProtocolVersion: negotiateProtocolVersion(requested, s.protocolVer),
		ServerInfo:      serverInfo{Name: s.name, Version: s.version},
		Capabilities:    s.capabilities(),
		Instructions:    s.instructions,
	}
}

// handleDiscover responds to server/discover (2026-07-28). Always succeeds:
// this is the stdio backward-compatibility probe and must not reject a
// client that has not yet chosen a version.
func (s *Server) handleDiscover() any {
	_, _, _, instructions := s.snapshotInfo()
	return discoverResult{
		ResultType:        resultTypeComplete,
		SupportedVersions: append([]string(nil), SupportedProtocolVersions...),
		Capabilities:      s.capabilities(),
		Instructions:      instructions,
		TTLMs:             s.listTTL(),
		CacheScope:        s.cacheScope(),
		Meta:              *s.resultMeta(),
	}
}

// listPage returns the requested page of a registry, ordered by key.
func listPage[T any](s *Server, req *request, registry map[string]T, key func(T) string) (page []T, next string, rerr *JSONRPCError) {
	s.mu.RLock()
	items := make([]T, 0, len(registry))
	for _, item := range registry {
		items = append(items, item)
	}
	s.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool { return key(items[i]) < key(items[j]) })

	cursor, err := req.str("cursor")
	if err == nil {
		page, next, err = paginate(items, cursor, s.listPageSize())
	}
	if err != nil {
		return nil, "", NewJSONRPCError(req.respID(), ErrCodeInvalidParams, "Invalid cursor")
	}
	return page, next, nil
}

// handleToolsList returns metadata for all registered tools.
func (s *Server) handleToolsList(req *request) (any, *JSONRPCError) {
	page, next, rerr := listPage(s, req, s.tools, func(t Tool) string { return t.Name })
	if rerr != nil {
		return nil, rerr
	}
	rt, ttl, scope, meta := s.decorateCacheable(req, s.listTTL())
	return toolsListResult{
		Tools:      page,
		NextCursor: next,
		ResultType: rt,
		TTLMs:      ttl,
		CacheScope: scope,
		Meta:       meta,
	}, nil
}

// handleToolsCall dispatches a tool call to the registered handler.
func (s *Server) handleToolsCall(ctx context.Context, req *request) (any, *JSONRPCError) {
	invalid := func(msg string) (any, *JSONRPCError) {
		return nil, NewJSONRPCError(req.respID(), ErrCodeInvalidParams, msg)
	}
	if req.params == nil {
		return invalid("Invalid params")
	}
	name, err := req.str("name")
	if err != nil {
		return invalid("Invalid params: " + err.Error())
	}
	args, err := req.arguments()
	if err != nil {
		return invalid("Invalid params: " + err.Error())
	}

	s.mu.RLock()
	tool, ok := s.tools[name]
	s.mu.RUnlock()
	rt, meta := s.decorateResult(req)
	res := toolCallResult{ResultType: rt, Meta: meta}
	if !ok {
		msg := "Unknown tool: " + clip(name)
		if req.modern {
			return invalid(msg)
		}
		// Legacy clients of this library expect an in-band error.
		res.IsError = true
		res.Content = []textContent{{Type: "text", Text: msg}}
		return res, nil
	}

	text, err := s.invokeTool(ctx, tool, args)
	if err != nil {
		res.IsError = true
		text = fmt.Sprintf("Error: %v", err)
	} else if tool.OutputSchema != nil {
		res.StructuredContent = structuredContent(text, req.modern)
	}
	res.Content = []textContent{{Type: "text", Text: text}}
	return res, nil
}

// structuredContent returns a tool's text output as structured content if it
// is JSON. Before 2026-07-28 only an object was allowed.
func structuredContent(text string, modern bool) json.RawMessage {
	text = strings.TrimSpace(text)
	if !json.Valid([]byte(text)) || !utf8.ValidString(text) || !modern && text[0] != '{' {
		return nil
	}
	return json.RawMessage(text)
}

func (s *Server) invokeTool(ctx context.Context, tool Tool, args map[string]any) (result string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			fmt.Fprintf(os.Stderr, "gomcp: tool %q panicked: %v\n", tool.Name, rec)
			err = fmt.Errorf("tool handler panicked")
		}
	}()
	if tool.Handler == nil {
		return "", fmt.Errorf("tool has no handler")
	}
	if schema, ok := tool.InputSchema.(InputSchema); ok {
		// Reported in-band, so the model can correct the call and retry.
		if err := schema.validate(args); err != nil {
			return "", err
		}
	}
	hctx, cancel := s.handlerContext(ctx, tool.Timeout)
	defer cancel()
	return tool.Handler(hctx, args)
}

// handleResourcesList returns metadata for all registered resources.
func (s *Server) handleResourcesList(req *request) (any, *JSONRPCError) {
	page, next, rerr := listPage(s, req, s.resources, func(r Resource) string { return r.URI })
	if rerr != nil {
		return nil, rerr
	}
	rt, ttl, scope, meta := s.decorateCacheable(req, s.listTTL())
	return resourcesListResult{
		Resources:  page,
		NextCursor: next,
		ResultType: rt,
		TTLMs:      ttl,
		CacheScope: scope,
		Meta:       meta,
	}, nil
}

func (s *Server) handleResourceTemplatesList(req *request) any {
	rt, ttl, scope, meta := s.decorateCacheable(req, s.listTTL())
	return resourceTemplatesListResult{
		ResourceTemplates: []resourceTemplate{},
		ResultType:        rt,
		TTLMs:             ttl,
		CacheScope:        scope,
		Meta:              meta,
	}
}

// handleResourcesRead reads a registered resource by URI and returns its content.
func (s *Server) handleResourcesRead(ctx context.Context, req *request) (any, *JSONRPCError) {
	uri, err := req.str("uri")
	if err != nil || req.params == nil {
		return nil, NewJSONRPCError(req.respID(), ErrCodeInvalidParams, "Invalid params")
	}

	s.mu.RLock()
	res, ok := s.resources[uri]
	s.mu.RUnlock()
	if !ok {
		return nil, NewJSONRPCError(req.respID(), ErrCodeInvalidParams, "Unknown resource: "+clip(uri))
	}

	content, err := s.invokeResource(ctx, res)
	if err != nil {
		return nil, NewJSONRPCError(req.respID(), ErrCodeApplication, err.Error())
	}

	rt, ttl, scope, meta := s.decorateCacheable(req, s.readTTL())
	return resourcesReadResult{
		Contents:   []resourceContent{{URI: res.URI, MimeType: res.MimeType, Text: content}},
		ResultType: rt,
		TTLMs:      ttl,
		CacheScope: scope,
		Meta:       meta,
	}, nil
}

func (s *Server) invokeResource(ctx context.Context, res Resource) (content string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			fmt.Fprintf(os.Stderr, "gomcp: resource %q panicked: %v\n", res.URI, rec)
			err = fmt.Errorf("resource handler panicked")
		}
	}()
	if res.Handler == nil {
		return "", fmt.Errorf("resource has no handler")
	}
	hctx, cancel := s.handlerContext(ctx, res.Timeout)
	defer cancel()
	return res.Handler(hctx)
}

// handlePromptsList returns metadata for all registered prompts.
func (s *Server) handlePromptsList(req *request) (any, *JSONRPCError) {
	page, next, rerr := listPage(s, req, s.prompts, func(p Prompt) string { return p.Name })
	if rerr != nil {
		return nil, rerr
	}
	rt, ttl, scope, meta := s.decorateCacheable(req, s.listTTL())
	return promptsListResult{
		Prompts:    page,
		NextCursor: next,
		ResultType: rt,
		TTLMs:      ttl,
		CacheScope: scope,
		Meta:       meta,
	}, nil
}

// handlePromptsGet builds and returns a prompt from the registered handler.
func (s *Server) handlePromptsGet(ctx context.Context, req *request) (any, *JSONRPCError) {
	invalid := func(msg string) (any, *JSONRPCError) {
		return nil, NewJSONRPCError(req.respID(), ErrCodeInvalidParams, msg)
	}
	name, err := req.str("name")
	if err != nil || req.params == nil {
		return invalid("Invalid params")
	}
	args, err := req.arguments()
	if err != nil {
		return invalid("Invalid params: " + err.Error())
	}

	s.mu.RLock()
	prompt, ok := s.prompts[name]
	s.mu.RUnlock()
	if !ok {
		return invalid("Unknown prompt: " + clip(name))
	}
	for _, a := range prompt.Arguments {
		_, isString := args[a.Name].(string)
		if args[a.Name] == nil {
			if a.Required {
				return invalid(fmt.Sprintf("Invalid params: missing required argument %q", a.Name))
			}
			delete(args, a.Name) // null means not sent
		} else if !isString { // MCP prompt arguments are always strings
			return invalid(fmt.Sprintf("Invalid params: argument %q must be a string", a.Name))
		}
	}

	messages, err := s.invokePrompt(ctx, prompt, args)
	if err != nil {
		return nil, NewJSONRPCError(req.respID(), ErrCodeApplication, err.Error())
	}
	// On the wire, content is always a content block. Copy before
	// converting: the handler may hand out a shared slice.
	wire := make([]PromptMessage, len(messages))
	for i, m := range messages {
		if text, ok := m.Content.(string); ok {
			m.Content = NewTextContent(text)
		}
		wire[i] = m
	}

	rt, meta := s.decorateResult(req)
	return promptsGetResult{Messages: wire, ResultType: rt, Meta: meta}, nil
}

func (s *Server) invokePrompt(ctx context.Context, prompt Prompt, args map[string]any) (messages []PromptMessage, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			fmt.Fprintf(os.Stderr, "gomcp: prompt %q panicked: %v\n", prompt.Name, rec)
			err = fmt.Errorf("prompt handler panicked")
		}
	}()
	if prompt.Handler == nil {
		return nil, fmt.Errorf("prompt has no handler")
	}
	hctx, cancel := s.handlerContext(ctx, prompt.Timeout)
	defer cancel()
	return prompt.Handler(hctx, args)
}
