package gomcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client is an MCP client speaking to a server over any transport.
// All methods are safe for concurrent use.
type Client interface {
	// Initialize negotiates a protocol version and returns the server's
	// identity. It probes with server/discover and speaks 2026-07-28 if the
	// server does; otherwise it falls back to the legacy initialize
	// handshake. Call it once before other requests.
	Initialize(ctx context.Context, clientName, clientVersion string) (*InitializeResult, error)
	// NotifyInitialized sends the notifications/initialized notice that
	// completes a legacy handshake. It does nothing once 2026-07-28 has been
	// negotiated, which has no handshake.
	NotifyInitialized(ctx context.Context) error
	// ListTools returns the server's registered tools.
	ListTools(ctx context.Context) ([]Tool, error)
	// CallTool invokes a tool and returns its text output.
	CallTool(ctx context.Context, name string, args map[string]any) (string, error)
	// ListResources returns the server's registered resources.
	ListResources(ctx context.Context) ([]Resource, error)
	// ReadResource reads one resource by URI.
	ReadResource(ctx context.Context, uri string) (string, error)
	// ListPrompts returns the server's registered prompts.
	ListPrompts(ctx context.Context) ([]Prompt, error)
	// GetPrompt renders one prompt with arguments.
	GetPrompt(ctx context.Context, name string, args map[string]any) ([]PromptMessage, error)
	// Close releases transport resources (HTTP: ends the server's session,
	// if it assigned one; stdio: shuts the subprocess down).
	Close() error
}

// ServerInfo identifies a server in an InitializeResult.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// InitializeResult is the server's response to initialize.
type InitializeResult struct {
	ProtocolVersion string     `json:"protocolVersion"`
	ServerInfo      ServerInfo `json:"serverInfo"`
	Instructions    string     `json:"instructions,omitempty"`
}

// ClientProtocolVersion is the protocol version HTTPClient and StdioClient
// prefer. Servers that do not speak it are offered
// LatestLegacyProtocolVersion instead.
const ClientProtocolVersion = DefaultProtocolVersion

// RPCError is a JSON-RPC error returned by the server.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error implements error.
func (e *RPCError) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }

// outbound is one message to send, before it is given a JSON-RPC id.
type outbound struct {
	method string
	params map[string]any
	// version is the negotiated revision, "" before negotiation.
	version string
	// bindings are the called tool's Mcp-Param-* headers (HTTP only).
	bindings []paramHeader
}

func (m outbound) encode(id *int64) ([]byte, error) {
	msg := map[string]any{"jsonrpc": "2.0", "method": m.method}
	if m.params != nil {
		msg["params"] = m.params
	}
	if id != nil {
		msg["id"] = *id
	}
	return json.Marshal(msg)
}

// rpcCaller issues one JSON-RPC request and decodes the result into out.
type rpcCaller interface {
	call(ctx context.Context, msg outbound, out any) error
	notify(ctx context.Context, msg outbound) error
}

// --- shared JSON-RPC plumbing ---

func decodeRPCResponse(body []byte, out any) error {
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *RPCError       `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("malformed response: %w", err)
	}
	if env.Error != nil {
		return env.Error
	}
	if len(env.Result) == 0 {
		return fmt.Errorf("response has no result: %s", snippet(body))
	}
	if out == nil {
		return nil
	}
	// 2026-07-28 results say what kind they are. Anything but "complete"
	// (say, a request for more input) must not be mistaken for an answer.
	var kind struct {
		ResultType string `json:"resultType"`
	}
	if json.Unmarshal(env.Result, &kind) == nil && kind.ResultType != "" && kind.ResultType != resultTypeComplete {
		return fmt.Errorf("unsupported result type %q", kind.ResultType)
	}
	if err := json.Unmarshal(env.Result, out); err != nil {
		return fmt.Errorf("decode result: %w", err)
	}
	return nil
}

// snippet trims a peer-supplied body for use in an error message.
func snippet(body []byte) string {
	const max = 4096
	body = bytes.TrimSpace(body)
	if len(body) > max {
		return string(body[:max]) + "..."
	}
	return string(body)
}

const (
	// discoverTimeout bounds the server/discover probe over HTTP, so a legacy
	// server that ignores unknown methods still gets its handshake.
	discoverTimeout = 5 * time.Second
	// maxListPages stops a server from paginating forever.
	maxListPages = 1000
	// maxCursorBytes keeps cursors, which are remembered, from adding up.
	maxCursorBytes = 64 << 10
	// maxJSONValues bounds what one result, or one whole list, decodes into.
	maxJSONValues = 1_000_000
)

// clientCore implements the Client methods over any rpcCaller.
type clientCore struct {
	c rpcCaller
	// http is set by the HTTP transport, which must send Mcp-Param-* headers
	// and refuse tools that misdeclare them.
	http bool

	mu         sync.RWMutex
	version    string // negotiated revision, "" before Initialize
	clientInfo map[string]string
	bindings   map[string][]paramHeader // by tool name, from ListTools
}

// request sends one request in the negotiated protocol's shape.
func (cc *clientCore) request(ctx context.Context, method string, params map[string]any, bindings []paramHeader, out any) error {
	cc.mu.RLock()
	version, info := cc.version, cc.clientInfo
	cc.mu.RUnlock()
	return cc.send(ctx, version, info, method, params, bindings, out)
}

func (cc *clientCore) send(ctx context.Context, version string, info map[string]string, method string, params map[string]any, bindings []paramHeader, out any) error {
	if version == ProtocolVersion20260728 {
		params["_meta"] = map[string]any{
			metaKeyProtocolVersion:    version,
			metaKeyClientInfo:         info,
			metaKeyClientCapabilities: map[string]any{},
		}
	}
	return cc.c.call(ctx, outbound{method: method, params: params, version: version, bindings: bindings}, out)
}

func (cc *clientCore) negotiated(version string, info map[string]string) {
	cc.mu.Lock()
	cc.version, cc.clientInfo, cc.bindings = version, info, nil
	cc.mu.Unlock()
}

// Initialize settles on a protocol revision with the server. The transports
// differ in which question is safe to ask first. Over HTTP it is
// server/discover. Over stdio some legacy servers exit when anything precedes
// initialize, so that goes first there, and only a server that rejects it is
// asked to discover.
func (cc *clientCore) Initialize(ctx context.Context, clientName, clientVersion string) (*InitializeResult, error) {
	info := map[string]string{"name": clientName, "version": clientVersion}
	if !cc.http {
		res, err := cc.handshake(ctx, info)
		var re *RPCError
		if errors.As(err, &re) {
			if modern, derr := cc.discover(ctx, info); derr == nil {
				return modern, nil
			}
		}
		return res, err
	}

	timeout := discoverTimeout
	if deadline, ok := ctx.Deadline(); ok { // leave time for the handshake
		timeout = min(timeout, time.Until(deadline)/2)
	}
	probe, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := cc.discover(probe, info)
	if err == nil || errors.Is(err, ErrUnauthorized) || ctx.Err() != nil {
		return res, err
	}
	// Any other failure may just be a legacy server's way of not knowing
	// server/discover. If the server is really down, this fails too.
	res, herr := cc.handshake(ctx, info)
	var re *RPCError
	if errors.As(herr, &re) && re.Code == ErrCodeMethodNotFound {
		// No legacy server either, so the probe hit a passing problem,
		// such as a slow start.
		res, herr = cc.discover(ctx, info)
	}
	if herr != nil {
		// %v: the caller should match on the handshake's error alone.
		return nil, fmt.Errorf("%w (server/discover probe: %v)", herr, err)
	}
	return res, nil
}

// handshake performs the legacy initialize request.
func (cc *clientCore) handshake(ctx context.Context, info map[string]string) (*InitializeResult, error) {
	res := &InitializeResult{}
	err := cc.send(ctx, "", nil, "initialize", map[string]any{
		"protocolVersion": LatestLegacyProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      info,
	}, nil, res)
	if err != nil {
		return nil, err
	}
	if !isSupportedProtocolVersion(res.ProtocolVersion) {
		return nil, fmt.Errorf("server speaks unsupported protocol version %q (client requested %q)", res.ProtocolVersion, LatestLegacyProtocolVersion)
	}
	version := res.ProtocolVersion
	if version == ProtocolVersion20260728 {
		version = "" // a handshake cannot negotiate it; stay in the legacy shape
	}
	cc.negotiated(version, info)
	return res, nil
}

// discover negotiates 2026-07-28 with a server that speaks it.
func (cc *clientCore) discover(ctx context.Context, info map[string]string) (*InitializeResult, error) {
	var res struct {
		SupportedVersions []string `json:"supportedVersions"`
		Instructions      string   `json:"instructions"`
		Meta              struct {
			ServerInfo ServerInfo `json:"io.modelcontextprotocol/serverInfo"`
		} `json:"_meta"`
	}
	var raw json.RawMessage
	if err := cc.send(ctx, ProtocolVersion20260728, info, "server/discover", map[string]any{}, nil, &raw); err != nil {
		return nil, err
	}
	budget := maxJSONValues
	if err := decodeBounded(raw, &budget, &res); err != nil {
		return nil, fmt.Errorf("decode result: %w", err)
	}
	if !containsString(res.SupportedVersions, ProtocolVersion20260728) {
		return nil, fmt.Errorf("server does not support %s", ProtocolVersion20260728)
	}
	cc.negotiated(ProtocolVersion20260728, info)
	return &InitializeResult{
		ProtocolVersion: ProtocolVersion20260728,
		ServerInfo:      res.Meta.ServerInfo,
		Instructions:    res.Instructions,
	}, nil
}

func (cc *clientCore) NotifyInitialized(ctx context.Context) error {
	cc.mu.RLock()
	version := cc.version
	cc.mu.RUnlock()
	if version == ProtocolVersion20260728 {
		return nil
	}
	return cc.c.notify(ctx, outbound{method: "notifications/initialized", version: version})
}

// listAll follows nextCursor until the server runs out of pages. All pages
// together may be as large as one response, and hold maxJSONValues values.
func listAll[T any](ctx context.Context, cc *clientCore, method, key string) ([]T, error) {
	all := []T{}
	var cursor json.RawMessage // opaque, so echoed exactly as received
	var total int64
	budget := maxJSONValues
	seen := map[string]bool{}
	for page := 0; page < maxListPages; page++ {
		params := map[string]any{}
		if cursor != nil {
			params["cursor"] = cursor
		}
		var raw json.RawMessage
		if err := cc.request(ctx, method, params, nil, &raw); err != nil {
			return nil, err
		}
		if total += int64(len(raw)); total > MaxResponseBytes {
			return nil, fmt.Errorf("%s: pages exceed %d bytes in total", method, MaxResponseBytes)
		}
		var res map[string]json.RawMessage
		if err := decodeBounded(raw, &budget, &res); err != nil {
			return nil, fmt.Errorf("decode result: %w", err)
		}
		var items []T
		if len(res[key]) > 0 {
			if err := json.Unmarshal(res[key], &items); err != nil {
				return nil, fmt.Errorf("decode result: %w", err)
			}
		}
		all = append(all, items...)

		cursor = res["nextCursor"]
		if c := string(cursor); c == "" || c == "null" || c == `""` {
			return all, nil
		}
		if len(cursor) > maxCursorBytes {
			return nil, fmt.Errorf("%s: pagination cursor exceeds %d bytes", method, maxCursorBytes)
		}
		if seen[string(cursor)] {
			return nil, fmt.Errorf("%s: server repeated a pagination cursor", method)
		}
		seen[string(cursor)] = true
	}
	return nil, fmt.Errorf("%s: more than %d pages", method, maxListPages)
}

// decodeBounded decodes raw, charging the JSON values in it to budget. A
// limit on bytes alone does not bound memory: "{}" takes two, but decodes
// into a map or struct a hundred times that size.
func decodeBounded(raw json.RawMessage, budget *int, out any) error {
	inString := false
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c == '"':
			inString = !inString
		case inString && c == '\\':
			i++
		case !inString && (c == ',' || c == '{' || c == '['):
			*budget--
		}
	}
	if *budget < 0 {
		return fmt.Errorf("more than %d JSON values", maxJSONValues)
	}
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func (cc *clientCore) ListTools(ctx context.Context) ([]Tool, error) {
	tools, err := listAll[Tool](ctx, cc, "tools/list", "tools")
	if err != nil {
		return nil, err
	}
	cc.mu.RLock()
	version := cc.version
	cc.mu.RUnlock()
	if !cc.http || version != ProtocolVersion20260728 {
		return tools, nil
	}
	valid := tools[:0]
	bindings := make(map[string][]paramHeader)
	for _, t := range tools {
		if t.paramHeaders, err = paramHeadersFromSchema(t.InputSchema, true); err != nil {
			continue // the spec has clients drop tools with invalid annotations
		}
		if len(t.paramHeaders) > 0 {
			bindings[t.Name] = t.paramHeaders
		}
		valid = append(valid, t)
	}
	cc.mu.Lock()
	cc.bindings = bindings
	cc.mu.Unlock()
	return valid, nil
}

func (cc *clientCore) toolBindings(name string) []paramHeader {
	cc.mu.RLock()
	defer cc.mu.RUnlock()
	return cc.bindings[name]
}

func (cc *clientCore) CallTool(ctx context.Context, name string, args map[string]any) (string, error) {
	var res struct {
		Content json.RawMessage `json:"content"`
		IsError bool            `json:"isError"`
	}
	params := map[string]any{"name": name}
	if len(args) > 0 {
		params["arguments"] = args
	}
	bindings := cc.toolBindings(name)
	err := cc.request(ctx, "tools/call", params, bindings, &res)
	var re *RPCError
	if cc.http && (errors.As(err, &re) && re.Code == ErrCodeHeaderMismatch || errors.Is(err, errUnsendable)) {
		// The tool's header annotations may be unknown or stale. The call
		// was refused before it ran, so refresh them and try once more.
		if _, lerr := cc.ListTools(ctx); lerr == nil {
			if fresh := cc.toolBindings(name); !reflect.DeepEqual(fresh, bindings) {
				err = cc.request(ctx, "tools/call", params, fresh, &res)
			}
		}
	}
	if err != nil {
		return "", err
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	budget := maxJSONValues
	if err := decodeBounded(res.Content, &budget, &blocks); err != nil {
		return "", fmt.Errorf("decode result: %w", err)
	}
	var sb strings.Builder
	for _, c := range blocks {
		sb.WriteString(c.Text)
	}
	if res.IsError {
		return sb.String(), fmt.Errorf("tool error: %s", sb.String())
	}
	return sb.String(), nil
}

func (cc *clientCore) ListResources(ctx context.Context) ([]Resource, error) {
	return listAll[Resource](ctx, cc, "resources/list", "resources")
}

func (cc *clientCore) ReadResource(ctx context.Context, uri string) (string, error) {
	var res struct {
		Contents json.RawMessage `json:"contents"`
	}
	if err := cc.request(ctx, "resources/read", map[string]any{"uri": uri}, nil, &res); err != nil {
		return "", err
	}
	var contents []struct {
		Text string `json:"text"`
	}
	budget := maxJSONValues
	if err := decodeBounded(res.Contents, &budget, &contents); err != nil {
		return "", fmt.Errorf("decode result: %w", err)
	}
	if len(contents) == 0 {
		return "", fmt.Errorf("resource %q returned no contents", uri)
	}
	return contents[0].Text, nil
}

func (cc *clientCore) ListPrompts(ctx context.Context) ([]Prompt, error) {
	return listAll[Prompt](ctx, cc, "prompts/list", "prompts")
}

func (cc *clientCore) GetPrompt(ctx context.Context, name string, args map[string]any) ([]PromptMessage, error) {
	var res struct {
		Messages json.RawMessage `json:"messages"`
	}
	params := map[string]any{"name": name}
	if len(args) > 0 {
		params["arguments"] = args
	}
	if err := cc.request(ctx, "prompts/get", params, nil, &res); err != nil {
		return nil, err
	}
	var messages []PromptMessage
	budget := maxJSONValues
	if err := decodeBounded(res.Messages, &budget, &messages); err != nil {
		return nil, fmt.Errorf("decode result: %w", err)
	}
	return messages, nil
}

// --- HTTP transport ---

// MaxResponseBytes caps one response body read by HTTPClient. A hostile
// or buggy server cannot OOM the client with an unbounded response.
const MaxResponseBytes int64 = 64 << 20 // 64 MiB

// HTTPClient is a Client over the MCP Streamable HTTP transport.
//
// Redirects are followed only within the server's own origin and only if
// they keep the request method; tool arguments and credentials are never
// forwarded to another host.
type HTTPClient struct {
	url    string
	token  string
	http   *http.Client
	core   *clientCore
	nextID int64
	mu     sync.Mutex

	authProvider func() string
	sessionID    string // assigned by a stateful legacy server
}

// NewHTTPClient returns a Client posting JSON-RPC messages to url.
func NewHTTPClient(url string) *HTTPClient {
	return NewHTTPClientWithToken(url, "")
}

// NewHTTPClientWithToken returns a Client that authenticates every request
// with `Authorization: Bearer <token>`. Prefer this over embedding
// credentials in the URL — URLs leak into logs and error messages.
func NewHTTPClientWithToken(url, token string) *HTTPClient {
	hc := &HTTPClient{url: url, token: token, http: &http.Client{CheckRedirect: checkRedirect}}
	hc.core = &clientCore{c: hc, http: true}
	return hc
}

// checkRedirect allows a redirect that keeps the method and stays on the
// same origin, or upgrades it from http to https on the default ports.
func checkRedirect(req *http.Request, via []*http.Request) error {
	prev := via[len(via)-1]
	from, to := prev.URL, req.URL
	upgrade := from.Scheme == "http" && to.Scheme == "https" &&
		defaultPort(from) == "80" && defaultPort(to) == "443"
	switch {
	case len(via) >= 10:
		return errors.New("stopped after 10 redirects")
	case req.Method != prev.Method:
		return errors.New("refusing redirect that changes the request method")
	case !strings.EqualFold(from.Hostname(), to.Hostname()),
		!upgrade && (from.Scheme != to.Scheme || defaultPort(from) != defaultPort(to)):
		return errors.New("refusing redirect to another origin")
	}
	return nil
}

func defaultPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// ErrUnauthorized is matched by errors.Is for any *AuthError.
var ErrUnauthorized = errors.New("unauthorized")

// AuthError is returned when the server answers HTTP 401.
type AuthError struct {
	// ResourceMetadata is the resource_metadata URL from the
	// WWW-Authenticate challenge (empty if absent).
	ResourceMetadata string
	// Body is the response body text.
	Body string
}

// Error implements error.
func (e *AuthError) Error() string {
	msg := "http 401: unauthorized"
	if e.Body != "" {
		msg = "http 401: " + e.Body
	}
	if e.ResourceMetadata != "" {
		msg += " (resource_metadata=" + e.ResourceMetadata + ")"
	}
	return msg
}

// Is reports whether target is ErrUnauthorized.
func (e *AuthError) Is(target error) bool { return target == ErrUnauthorized }

// newAuthError builds an AuthError from a 401 response.
func newAuthError(h http.Header, body []byte) *AuthError {
	ae := &AuthError{Body: strings.TrimSpace(string(body))}
	for _, ch := range h.Values("WWW-Authenticate") {
		if v, ok := challengeParam(ch, "resource_metadata"); ok {
			ae.ResourceMetadata = v
			break
		}
	}
	return ae
}

// challengeParam extracts a quoted auth-param value, honouring backslash
// escapes inside the quoted string.
func challengeParam(challenge, name string) (string, bool) {
	rest := challenge
	for {
		i := strings.Index(rest, name+"=\"")
		if i < 0 {
			return "", false
		}
		if i > 0 && rest[i-1] != ' ' && rest[i-1] != ',' {
			rest = rest[i+len(name):]
			continue
		}
		var sb strings.Builder
		q := rest[i+len(name)+2:]
		for j := 0; j < len(q); j++ {
			switch q[j] {
			case '\\':
				if j+1 < len(q) {
					j++
					sb.WriteByte(q[j])
				}
			case '"':
				return sb.String(), true
			default:
				sb.WriteByte(q[j])
			}
		}
		return "", false
	}
}

// SetAuthProvider sets a per-request Authorization header provider. Its
// value is used verbatim and wins over the static token; an empty value
// falls back to the static token; nil clears the provider.
func (c *HTTPClient) SetAuthProvider(fn func() string) {
	c.mu.Lock()
	c.authProvider = fn
	c.mu.Unlock()
}

// WithAuthHeader is a chainable SetAuthProvider.
func (c *HTTPClient) WithAuthHeader(fn func() string) *HTTPClient {
	c.SetAuthProvider(fn)
	return c
}

func (c *HTTPClient) setAuth(h http.Header) {
	c.mu.Lock()
	p := c.authProvider
	c.mu.Unlock()
	if p != nil {
		if v := p(); v != "" {
			h.Set("Authorization", v)
			return
		}
	}
	if c.token != "" {
		h.Set("Authorization", "Bearer "+c.token)
	}
}

// post sends one message and returns the raw HTTP response.
func (c *HTTPClient) post(ctx context.Context, msg outbound, id *int64) (*http.Response, error) {
	payload, err := msg.encode(id)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if msg.version == ProtocolVersion20260728 {
		if err := setRequestHeaders(req.Header, msg.method, msg.params, msg.bindings); err != nil {
			return nil, err
		}
	} else {
		if msg.version != "" {
			req.Header.Set(headerProtocolVersion, msg.version)
		}
		c.mu.Lock()
		session := c.sessionID
		c.mu.Unlock()
		if session != "" && msg.method != "initialize" {
			req.Header.Set(headerSessionID, session)
		}
	}
	c.setAuth(req.Header)
	return c.http.Do(req)
}

func (c *HTTPClient) call(ctx context.Context, msg outbound, out any) error {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()

	resp, err := c.post(ctx, msg, &id)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusAccepted:
		return fmt.Errorf("unexpected 202 for request %q", msg.method)
	default:
		return errorFromStatus(resp)
	}

	var body []byte
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt == "text/event-stream" {
		body, err = readSSEResponse(resp.Body, id)
	} else if body, err = readCapped(resp.Body, MaxResponseBytes); err == nil && json.Valid(body) && !isResponseTo(body, id) {
		err = errors.New("response does not match the request id")
	}
	if err != nil {
		return err
	}
	if msg.method == "initialize" {
		c.mu.Lock()
		c.sessionID = resp.Header.Get(headerSessionID)
		c.mu.Unlock()
	}
	return decodeRPCResponse(body, out)
}

func (c *HTTPClient) notify(ctx context.Context, msg outbound) error {
	resp, err := c.post(ctx, msg, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		err := errorFromStatus(resp)
		if errors.Is(err, ErrUnauthorized) {
			return err
		}
		return fmt.Errorf("notify %q: %w", msg.method, err)
	}
	_, _ = io.CopyN(io.Discard, resp.Body, 4096) // enough to reuse the connection
	return nil
}

// errorFromStatus turns a non-2xx response into an AuthError, the JSON-RPC
// error in its body (2026-07-28 pairs those with 4xx), or a plain error. A
// proxy's own {"error": ...} body is none of ours and keeps its status.
func errorFromStatus(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		return newAuthError(resp.Header, body)
	}
	var env struct {
		JSONRPC string    `json:"jsonrpc"`
		Error   *RPCError `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.JSONRPC == "2.0" && env.Error != nil && env.Error.Code != 0 {
		return env.Error
	}
	return fmt.Errorf("http %d: %s", resp.StatusCode, snippet(body))
}

// readCapped reads all of r, failing rather than truncating beyond max.
func readCapped(r io.Reader, max int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, max+1))
	if err == nil && int64(len(body)) > max {
		err = fmt.Errorf("response exceeds %d bytes", max)
	}
	return body, err
}

// isResponseTo reports whether body answers request id: a response rather
// than a request or notification, carrying that id. An error may carry a
// null id, when the server could not read the request's.
func isResponseTo(body []byte, id int64) bool {
	var env struct {
		ID     json.RawMessage `json:"id"`
		Method *string         `json:"method"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil || env.Method != nil {
		return false
	}
	if len(env.ID) == 0 || string(env.ID) == "null" {
		return len(env.Error) > 0
	}
	got, ok := parseResponseID(env.ID)
	return ok && got == id
}

// parseResponseID reads one of our integer ids back. Peers that keep numbers
// as doubles or ids as strings echo 1 as 1.0 or "1".
func parseResponseID(raw json.RawMessage) (int64, bool) {
	f, err := strconv.ParseFloat(strings.Trim(string(raw), `"`), 64)
	id := int64(f)
	return id, err == nil && float64(id) == f
}

// readSSEResponse reads events until the one answering request id. The
// server may send notifications on the stream first, and need not close it
// afterwards.
func readSSEResponse(r io.Reader, id int64) ([]byte, error) {
	br := bufio.NewReader(io.LimitReader(r, MaxResponseBytes))
	if bom, _ := br.Peek(3); string(bom) == "\ufeff" {
		_, _ = br.Discard(3)
	}
	var data []byte
	for {
		line, err := readMessage(br, nil, 0)
		if err != nil && err != io.EOF {
			return nil, err
		}
		line = bytes.TrimRight(line, "\r\n")
		if err == io.EOF || len(line) == 0 { // end of event
			if len(data) > 0 && isResponseTo(data, id) {
				return data, nil
			}
			if err == io.EOF {
				return nil, errors.New("event stream ended without a response")
			}
			data = nil
			continue
		}
		if d, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if data != nil {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(d, []byte(" "))...)
		}
	}
}

func (c *HTTPClient) Initialize(ctx context.Context, name, version string) (*InitializeResult, error) {
	return c.core.Initialize(ctx, name, version)
}
func (c *HTTPClient) NotifyInitialized(ctx context.Context) error {
	return c.core.NotifyInitialized(ctx)
}
func (c *HTTPClient) ListTools(ctx context.Context) ([]Tool, error) {
	return c.core.ListTools(ctx)
}
func (c *HTTPClient) CallTool(ctx context.Context, name string, args map[string]any) (string, error) {
	return c.core.CallTool(ctx, name, args)
}
func (c *HTTPClient) ListResources(ctx context.Context) ([]Resource, error) {
	return c.core.ListResources(ctx)
}
func (c *HTTPClient) ReadResource(ctx context.Context, uri string) (string, error) {
	return c.core.ReadResource(ctx, uri)
}
func (c *HTTPClient) ListPrompts(ctx context.Context) ([]Prompt, error) {
	return c.core.ListPrompts(ctx)
}
func (c *HTTPClient) GetPrompt(ctx context.Context, name string, args map[string]any) ([]PromptMessage, error) {
	return c.core.GetPrompt(ctx, name, args)
}

// Close ends the session if a legacy server assigned one, on a best-effort
// basis. Otherwise it is a no-op.
func (c *HTTPClient) Close() error {
	c.mu.Lock()
	session := c.sessionID
	c.sessionID = ""
	c.mu.Unlock()
	if session == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.url, nil)
	if err != nil {
		return nil
	}
	req.Header.Set(headerSessionID, session)
	c.setAuth(req.Header)
	if resp, err := c.http.Do(req); err == nil {
		resp.Body.Close()
	}
	return nil
}

// --- stdio transport ---

// StdioClient is a Client that spawns a server subprocess and speaks MCP
// stdio (newline-delimited JSON-RPC) over its pipes.
//
// A single lifetime reader goroutine demultiplexes responses by JSON-RPC
// id. A timed-out call does not desync the stream: its late response matches
// no pending call and is discarded, and the next call still receives its own.
type StdioClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	core   *clientCore
	nextID int64
	mu     sync.Mutex

	// writing is held by the one write in progress; see write.
	writing chan struct{}

	pendingMu  sync.Mutex
	pending    map[int64]stdioCall
	abandoned  map[int64]int // sizes of requests sent but no longer awaited
	closed     bool
	readerDone chan struct{}
}

type stdioCall struct {
	reply chan stdioReply
	size  int // of the request
}

type stdioReply struct {
	body []byte
	err  error
}

// stdioCloseGrace is how long Close lets the subprocess exit on its own
// after its stdin closes, before killing it.
const stdioCloseGrace = 2 * time.Second

// maxAbandoned bounds the record of requests a server never answers.
const maxAbandoned = 1024

// NewStdioClient starts the server binary at path (with optional args) and
// connects over stdio.
func NewStdioClient(path string, args ...string) (*StdioClient, error) {
	cmd := exec.Command(path, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	sc := &StdioClient{
		cmd:        cmd,
		stdin:      stdin,
		writing:    make(chan struct{}, 1),
		pending:    make(map[int64]stdioCall),
		abandoned:  make(map[int64]int),
		readerDone: make(chan struct{}),
	}
	sc.core = &clientCore{c: sc}
	go sc.readLoop(stdout)
	return sc, nil
}

// readLoop is the single lifetime reader. It matches each response to the
// pending request id. Anything else is discarded: late replies to timed-out
// calls, notifications, and the server's own requests, whose ids live in a
// separate space and must not be mistaken for ours.
func (c *StdioClient) readLoop(r io.Reader) {
	defer close(c.readerDone)
	br := bufio.NewReader(r)
	for {
		line, err := readMessage(br, nil, MaxResponseBytes)
		if errors.Is(err, errMessageTooLarge) {
			// Whose response it was is unknowable, so nobody keeps waiting.
			c.failAllPending(fmt.Errorf("server sent a message over %d bytes", MaxResponseBytes))
			continue
		}
		if err != nil {
			c.failAllPending(fmt.Errorf("stdio stream closed: %w", err))
			return
		}
		var env struct {
			ID     json.RawMessage `json:"id"`
			Method *string         `json:"method"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(line, &env) != nil || env.Method != nil {
			continue
		}
		var ch chan stdioReply
		if id, ok := parseResponseID(env.ID); ok {
			ch = c.takePending(id)
		} else if len(env.Error) > 0 && (len(env.ID) == 0 || string(env.ID) == "null") {
			ch = c.takeNullID(env.Error)
		}
		if ch != nil {
			ch <- stdioReply{body: line} // buffered cap 1; never blocks
		}
	}
}

// takePending removes and returns the channel waiting on id, if any.
func (c *StdioClient) takePending(id int64) chan stdioReply {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	call := c.pending[id]
	delete(c.pending, id)
	delete(c.abandoned, id)
	return call.reply
}

// abandon stops waiting for a request that was sent. It stays on record,
// because the server may yet answer it with an error that names no id.
func (c *StdioClient) abandon(id int64) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if call, waiting := c.pending[id]; waiting {
		delete(c.pending, id)
		c.abandoned[id] = call.size
		if len(c.abandoned) > maxAbandoned { // the smallest matters least
			smallest := id
			for old, size := range c.abandoned {
				if size < c.abandoned[smallest] {
					smallest = old
				}
			}
			delete(c.abandoned, smallest)
		}
	}
}

// takeNullID returns the channel of the call that an error without an id is
// about, or nil if that is unknown or an abandoned one.
//
// JSON-RPC allows a null id only for a request that could not be read. Other
// codes come from servers that wrongly answer notifications; blaming a call
// for those would lose its real result. We send valid JSON, so an unreadable
// line must have been too large, which makes it the largest one outstanding:
// if the error was for a smaller one, the largest has been, or will be,
// refused as well.
func (c *StdioClient) takeNullID(errObj json.RawMessage) chan stdioReply {
	var e struct {
		Code float64 `json:"code"`
	}
	_ = json.Unmarshal(errObj, &e) // a malformed error has no usable code
	if e.Code != ErrCodeInvalidRequest && e.Code != ErrCodeParse {
		return nil
	}

	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	var largest int64
	size := -1
	for id, call := range c.pending {
		if call.size > size {
			largest, size = id, call.size
		}
	}
	for id, s := range c.abandoned {
		if s > size {
			largest, size = id, s
		}
	}
	reply := c.pending[largest].reply
	delete(c.pending, largest)
	delete(c.abandoned, largest)
	return reply
}

// failAllPending unblocks every waiting call.
func (c *StdioClient) failAllPending(err error) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	for id, call := range c.pending {
		delete(c.pending, id)
		call.reply <- stdioReply{err: err}
	}
}

// write sends one line. A server that stops reading blocks the pipe, so the
// write runs aside and ctx still bounds the caller. Only one write is in
// progress at a time; callers whose ctx ends while they queue send nothing.
// started reports whether any of the line may reach the server. If it is true
// and ctx ended, the rest of the line still follows, keeping the framing.
func (c *StdioClient) write(ctx context.Context, payload []byte) (started bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	select {
	case c.writing <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	c.pendingMu.Lock()
	closed := c.closed
	c.pendingMu.Unlock()
	if closed {
		<-c.writing
		return false, errors.New("client closed")
	}
	done := make(chan error, 1)
	go func() {
		_, err := c.stdin.Write(append(payload, '\n'))
		<-c.writing
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			return true, fmt.Errorf("write: %w", err)
		}
		return true, nil
	case <-ctx.Done():
		return true, ctx.Err()
	}
}

// cancelRequest tells the server, in the background, that nobody is waiting
// for request id any more.
func (c *StdioClient) cancelRequest(id int64) {
	msg := outbound{method: "notifications/cancelled", params: map[string]any{"requestId": id}}
	if b, err := msg.encode(nil); err == nil {
		go func() { _, _ = c.write(context.Background(), b) }()
	}
}

func (c *StdioClient) call(ctx context.Context, msg outbound, out any) error {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	payload, err := msg.encode(&id)
	if err != nil {
		return err
	}

	ch := make(chan stdioReply, 1)
	c.pendingMu.Lock()
	c.pending[id] = stdioCall{reply: ch, size: len(payload)}
	c.pendingMu.Unlock()
	defer func() { // on the way out by error; otherwise already removed
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
	}()

	// initialize is the one request that may not be cancelled.
	cancellable := msg.method != "initialize"
	if started, err := c.write(ctx, payload); err != nil {
		if started && ctx.Err() != nil {
			c.abandon(id)
			if cancellable {
				c.cancelRequest(id)
			}
		}
		return err
	}
	var reply stdioReply
	select {
	case reply = <-ch:
	case <-ctx.Done():
		c.abandon(id)
		if cancellable {
			c.cancelRequest(id)
		}
		return ctx.Err()
	case <-c.readerDone:
		// The reader may have delivered just before it stopped.
		select {
		case reply = <-ch:
		default:
			reply.err = errors.New("stdio stream closed")
		}
	}
	if reply.err != nil {
		return reply.err
	}
	return decodeRPCResponse(reply.body, out)
}

func (c *StdioClient) notify(ctx context.Context, msg outbound) error {
	payload, err := msg.encode(nil)
	if err != nil {
		return err
	}
	_, err = c.write(ctx, payload)
	return err
}

func (c *StdioClient) Initialize(ctx context.Context, name, version string) (*InitializeResult, error) {
	return c.core.Initialize(ctx, name, version)
}
func (c *StdioClient) NotifyInitialized(ctx context.Context) error {
	return c.core.NotifyInitialized(ctx)
}
func (c *StdioClient) ListTools(ctx context.Context) ([]Tool, error) {
	return c.core.ListTools(ctx)
}
func (c *StdioClient) CallTool(ctx context.Context, name string, args map[string]any) (string, error) {
	return c.core.CallTool(ctx, name, args)
}
func (c *StdioClient) ListResources(ctx context.Context) ([]Resource, error) {
	return c.core.ListResources(ctx)
}
func (c *StdioClient) ReadResource(ctx context.Context, uri string) (string, error) {
	return c.core.ReadResource(ctx, uri)
}
func (c *StdioClient) ListPrompts(ctx context.Context) ([]Prompt, error) {
	return c.core.ListPrompts(ctx)
}
func (c *StdioClient) GetPrompt(ctx context.Context, name string, args map[string]any) ([]PromptMessage, error) {
	return c.core.GetPrompt(ctx, name, args)
}

// Close closes the subprocess's stdin, which ends a well-behaved server,
// and kills it if it has not exited within a short grace period.
func (c *StdioClient) Close() error {
	c.pendingMu.Lock()
	if c.closed {
		c.pendingMu.Unlock()
		<-c.readerDone
		return nil
	}
	c.closed = true
	c.pendingMu.Unlock()

	_ = c.stdin.Close()
	exited := make(chan error, 1)
	go func() { exited <- c.cmd.Wait() }()
	var err error
	select {
	case err = <-exited:
	case <-time.After(stdioCloseGrace):
		_ = c.cmd.Process.Kill()
		err = <-exited
	}
	<-c.readerDone // Wait closed the pipe; the reader drains pending calls
	return err
}
