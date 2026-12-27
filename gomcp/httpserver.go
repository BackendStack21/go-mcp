package gomcp

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"
)

// Handler returns an http.Handler exposing the server over the MCP
// Streamable HTTP transport (protocol versions 2025-03-26 and later).
//
// Each POST body carries one JSON-RPC 2.0 message (a JSON object — arrays,
// i.e. JSON-RPC batches, are rejected with -32600, matching the stdio
// framing of one message per request). Responses are application/json,
// or text/event-stream (a single event) when the client's Accept header
// prefers SSE. Notifications are answered with 202 and no body.
//
// The transport is stateless: there is no session state, no server-initiated
// GET stream, and DELETE is not supported. GET, DELETE, and PUT return 405.
// Content-Type must be application/json; anything else is a 415.
//
// A 2026-07-28 request must carry MCP-Protocol-Version, Mcp-Method, and
// Mcp-Name headers (plus Mcp-Param-* for annotated arguments) that agree with
// its body; otherwise it gets 400 with a -32020 error. It also gets 400 when
// it cannot be parsed or its _meta is incomplete, and 404 for an unknown
// method. Every other error, bad params included, is a JSON-RPC error with
// status 200. For older clients all errors are, except that a wrong or
// unsupported version or a contradicting header is a 400.
//
// With no authentication and no allowed origins set, a request that arrives on
// a loopback address gets 403 unless its Host is localhost or a loopback
// address, so that web pages cannot reach it by DNS rebinding. In case a proxy
// has rewritten Host, it also gets 403 if its Origin is "null" or a plain http
// one that is not local; that applies with SetAuthFunc too. Neither check
// protects an open server reached over any other address, such as a LAN one, a
// published container port or a Unix socket, or behind a proxy that removes or
// rewrites Origin.
//
// ListenAndServe and Serve time out slow clients. When mounting the Handler on
// an http.Server of your own, set its ReadTimeout and WriteTimeout.
//
// Message size and handler behavior follow the Server's existing settings
// (MaxRequestBytes, HandlerTimeout).
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

// Default HTTP server timeouts. These bound header reads, full request
// reads, and idle keep-alive connections so a slow or hostile client
// cannot pin goroutines and file descriptors indefinitely (slowloris).
const (
	defaultReadHeaderTimeout = 10 * time.Second
	defaultReadTimeout       = 30 * time.Second
	defaultIdleTimeout       = 120 * time.Second
	defaultWriteTimeout      = 60 * time.Second // plus one second per minWriteRate bytes

	minWriteRate = 8 << 10 // bytes per second
)

// newHTTPServer builds the http.Server used by ListenAndServe and Serve.
func (s *Server) newHTTPServer() *http.Server {
	return &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		ReadTimeout:       defaultReadTimeout,
		IdleTimeout:       defaultIdleTimeout,
		BaseContext: func(net.Listener) context.Context {
			return context.WithValue(context.Background(), ownServerKey{}, true)
		},
	}
}

// ownServerKey marks requests that arrive through newHTTPServer. An
// application that mounts Handler on its own http.Server sets its own limits.
type ownServerKey struct{}

// ListenAndServe starts an HTTP server on addr serving the MCP Streamable
// HTTP transport. It blocks until the listener fails or the process exits.
func (s *Server) ListenAndServe(addr string) error {
	hs := s.newHTTPServer()
	hs.Addr = addr
	return hs.ListenAndServe()
}

// Serve accepts connections on an existing listener, serving the MCP
// Streamable HTTP transport. It blocks until the listener fails.
func (s *Server) Serve(l net.Listener) error {
	return s.newHTTPServer().Serve(l)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	boundWrite(w, r, 0) // for the short replies below; writeRPC starts afresh

	s.mu.RLock()
	authToken := s.authToken
	allowedOrigins := s.allowedOrigins
	authFunc := s.authFunc
	metaURL := s.resourceMetadataURL
	prm := s.protectedResourceMeta
	s.mu.RUnlock()

	// RFC 9728 metadata is public: served before the origin and auth checks.
	if prm != nil && r.Method == http.MethodGet && r.URL.Path == "/.well-known/oauth-protected-resource" {
		w.Header().Set("Content-Type", "application/json")
		w.Write(prm)
		return
	}

	// Origin check first: a cross-site request never reaches dispatch.
	if len(allowedOrigins) > 0 && r.Header.Get("Origin") != "" && !containsString(allowedOrigins, r.Header.Get("Origin")) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	// Without an allowlist, look for signs of DNS rebinding instead. A static
	// token needs neither check. An auth func gets the second one, as it may
	// accept what comes from this machine, which a rebound page does.
	if len(allowedOrigins) == 0 && (authFunc != nil || authToken == "") {
		if authFunc == nil && foreignHostOnLoopback(r) {
			http.Error(w, "host not allowed: use localhost or a loopback address, or configure authentication or allowed origins on the server", http.StatusForbidden)
			return
		}
		if rebindableOriginOnLoopback(r) {
			http.Error(w, "origin not allowed: set a token, or add an http origin to the allowed origins on the server", http.StatusForbidden)
			return
		}
	}

	authorized := true
	if authFunc != nil {
		authorized = authFunc(r)
	} else if authToken != "" {
		// The auth scheme is case-insensitive (RFC 9110); the token is not.
		scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		authorized = ok && strings.EqualFold(scheme, "Bearer") && constantTimeEqual(token, authToken)
	}
	if !authorized {
		challenge := `Bearer realm="mcp"`
		if metaURL != "" {
			esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(metaURL)
			challenge += `, resource_metadata="` + esc + `"`
		}
		w.Header().Set("WWW-Authenticate", challenge)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse the media type strictly: "application/json" (optionally with
	// charset parameters), not look-alikes such as "application/jsonx".
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}

	// A negative MaxRequestBytes disables the cap for stdio, but the HTTP
	// transport always enforces one so a remote peer can never OOM the
	// process.
	s.mu.RLock()
	maxReq := s.MaxRequestBytes
	s.mu.RUnlock()
	if maxReq <= 0 || maxReq > DefaultMaxRequestBytes {
		maxReq = DefaultMaxRequestBytes
	}
	// Until 2026-07-28, protocol errors are HTTP 200 with a JSON-RPC error.
	strict := r.Header.Get(headerProtocolVersion) == ProtocolVersion20260728
	status := func(code int) int {
		if strict {
			return code
		}
		return http.StatusOK
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxReq))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeRPC(w, r, status(http.StatusRequestEntityTooLarge), tooLargeError(maxReq))
			return
		}
		http.Error(w, "cannot read request body", http.StatusBadRequest)
		return
	}

	// The body is one message, not a stream: unlike a stdio line it may
	// contain newlines, and anything after the first value is an error.
	req, perr := parseMessage(body)
	if perr != nil {
		writeRPC(w, r, status(http.StatusBadRequest), perr)
		return
	}
	if req == nil { // a JSON-RPC response; accepted and ignored
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if e := req.checkEnvelope(); e != nil {
		writeRPC(w, r, http.StatusBadRequest, e)
		return
	}
	if e := s.checkHTTPHeaders(r.Header, req); e != nil {
		writeRPC(w, r, http.StatusBadRequest, e)
		return
	}
	if req.isNotification() {
		s.handleNotification(req.method)
		w.WriteHeader(http.StatusAccepted)
		return
	}

	resp := s.dispatch(r.Context(), req)
	code := http.StatusOK
	if e, ok := resp.(*JSONRPCError); ok && req.modern && e.Error.Code == ErrCodeMethodNotFound {
		code = http.StatusNotFound
	}
	writeRPC(w, r, code, resp)
}

// foreignHostOnLoopback reports whether a request that arrived on a loopback
// address was meant for some other host. That is what DNS rebinding looks
// like: a web page points its own domain at 127.0.0.1, and the browser then
// lets it talk to a local server as if that were the page's own.
func foreignHostOnLoopback(r *http.Request) bool {
	local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	return ok && isLoopback(local.String()) && !isLoopback(r.Host)
}

// rebindableOriginOnLoopback reports whether a request that arrived on a
// loopback address comes from a page that could be using DNS rebinding. This
// still shows when a proxy has rewritten Host. Such a page has a plain http
// origin, since the attacker has no certificate that a server of ours would
// present, or hides it as "null". Pages on this machine and https ones pass.
func rebindableOriginOnLoopback(r *http.Request) bool {
	local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok || !isLoopback(local.String()) {
		return false
	}
	for _, origin := range r.Header.Values("Origin") {
		scheme, host, _ := strings.Cut(origin, "://")
		if strings.EqualFold(origin, "null") || strings.EqualFold(scheme, "http") && !isLoopback(host) {
			return true
		}
	}
	return false
}

// isLoopback reports whether host, with or without a port, is "localhost" or
// a loopback IP address. It never consults DNS, which the attacker controls.
func isLoopback(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

// writeRPC sends one JSON-RPC response as JSON, or as a single SSE event if
// the client prefers that.
func writeRPC(w http.ResponseWriter, r *http.Request, code int, resp any) {
	body := encodeResponse(resp)
	boundWrite(w, r, len(body))
	if code == http.StatusOK && wantsSSE(r.Header.Get("Accept")) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(code)
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(append(body, '\n'))
}

// boundWrite limits how long a client may take to read a response of size
// bytes, so that one that stops reading cannot pin the connection. A large
// response gets time in proportion. It applies only on our own http.Server.
func boundWrite(w http.ResponseWriter, r *http.Request, size int) {
	if r.Context().Value(ownServerKey{}) != nil {
		allowed := defaultWriteTimeout + time.Duration(size/minWriteRate)*time.Second
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(allowed))
	}
}

// wantsSSE reports whether the client's Accept header asks for SSE in
// preference to plain JSON.
func wantsSSE(accept string) bool {
	for _, part := range strings.Split(accept, ",") {
		mt := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		if mt == "text/event-stream" {
			return true
		}
		if mt == "application/json" {
			return false
		}
	}
	return false
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// constantTimeEqual compares tokens without leaking their contents or length
// through timing. Hashing first gives ConstantTimeCompare equal-length inputs.
func constantTimeEqual(a, b string) bool {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}
