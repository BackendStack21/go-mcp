package gomcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"
)

// JSONRPCRequest is a JSON-RPC 2.0 request.
type JSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// JSONRPCResponse is a JSON-RPC 2.0 success response.
type JSONRPCResponse struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id"`
	Result  any    `json:"result"`
}

// JSONRPCError is a JSON-RPC 2.0 error response.
type JSONRPCError struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Error   RPCErrorDetail `json:"error"`
}

// RPCErrorDetail holds the error code, message, and optional data.
type RPCErrorDetail struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// NewJSONRPCError creates a new JSON-RPC error response.
func NewJSONRPCError(id any, code int, message string) *JSONRPCError {
	return NewJSONRPCErrorWithData(id, code, message, nil)
}

// NewJSONRPCErrorWithData creates a JSON-RPC error response with a data
// payload (used by MCP for UnsupportedProtocolVersionError, etc.).
func NewJSONRPCErrorWithData(id any, code int, message string, data any) *JSONRPCError {
	return &JSONRPCError{
		JSONRPC: "2.0",
		ID:      id,
		Error: RPCErrorDetail{
			Code:    code,
			Message: message,
			Data:    data,
		},
	}
}

// request is one decoded inbound message plus the protocol facts dispatch
// needs. Params are decoded once, with exact-case keys.
type request struct {
	// id is nil for a notification. Otherwise it is the raw JSON string or
	// number, echoed verbatim so large integers keep their precision.
	id     json.RawMessage
	method string
	params map[string]json.RawMessage

	// version is the revision declared in params._meta ("" when absent).
	version string
	// modern reports a well-formed 2026-07-28 request.
	modern bool
}

func (r *request) isNotification() bool { return r.id == nil }

// respID is the id for a response: the request's own, or null.
func (r *request) respID() any {
	if r.id == nil {
		return nil
	}
	return r.id
}

// str reads a string param. A missing or null param is "" with no error.
func (r *request) str(key string) (string, error) {
	var v string
	if raw, ok := r.params[key]; ok {
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", fmt.Errorf("%s must be a string", key)
		}
	}
	return v, nil
}

// arguments reads the "arguments" object, never returning a nil map.
func (r *request) arguments() (map[string]any, error) {
	args := map[string]any{}
	if raw, ok := r.params["arguments"]; ok {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, errors.New("arguments must be an object")
		}
		if args == nil { // explicit null
			args = map[string]any{}
		}
	}
	return args, nil
}

// decodeObject decodes a JSON object into its raw members. Unlike decoding
// into a struct, keys match case-sensitively: encoding/json would accept
// "METHOD" for "method", letting a message mean one thing to a gateway
// inspecting it and another to this server.
func decodeObject(raw []byte) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	return obj, nil
}

// isEmptyArray reports whether raw is []. Some languages (PHP) encode an
// empty map that way, and it is unambiguous, so it passes for an omitted
// object where one was optional.
func isEmptyArray(raw json.RawMessage) bool {
	var list []json.RawMessage
	return raw[0] == '[' && json.Unmarshal(raw, &list) == nil && len(list) == 0
}

// maxIDBytes caps a request id. Ids are echoed, and escaping can make the echo
// six times larger than the id.
const maxIDBytes = 1024

// parseMessage decodes one inbound JSON-RPC message. It returns (nil, nil)
// for a JSON-RPC response: this server sends no requests, so there is
// nothing to correlate it with and the spec forbids answering it.
func parseMessage(msg []byte) (*request, *JSONRPCError) {
	invalid := func(id any) *JSONRPCError {
		return NewJSONRPCError(id, ErrCodeInvalidRequest, "Invalid Request")
	}
	// JSON is UTF-8. encoding/json would quietly replace bad bytes, so what
	// we act on could differ from what a gateway in front of us saw.
	if !utf8.Valid(msg) {
		return nil, NewJSONRPCError(nil, ErrCodeParse, "Parse error")
	}
	obj, err := decodeObject(msg)
	if err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return nil, invalid(nil)
		}
		return nil, NewJSONRPCError(nil, ErrCodeParse, "Parse error")
	}

	var version, method string
	if raw, ok := obj["jsonrpc"]; ok && json.Unmarshal(raw, &version) != nil {
		return nil, invalid(nil)
	}
	if raw, ok := obj["method"]; ok && json.Unmarshal(raw, &method) != nil {
		return nil, invalid(nil)
	}
	if _, hasMethod := obj["method"]; !hasMethod && version == "2.0" {
		_, hasResult := obj["result"]
		_, hasError := obj["error"]
		if hasResult || hasError {
			return nil, nil
		}
	}

	req := &request{method: method}
	if raw, ok := obj["id"]; ok {
		// MCP ids are strings or numbers. Null in particular is not a
		// notification: the peer is waiting for an answer.
		if c := raw[0]; c != '"' && c != '-' && (c < '0' || c > '9') {
			return nil, invalid(nil)
		}
		if len(raw) > maxIDBytes {
			return nil, invalid(nil)
		}
		req.id = raw
	}
	if version != "2.0" || method == "" {
		return nil, invalid(req.respID())
	}
	if raw, ok := obj["params"]; ok && !isEmptyArray(raw) {
		if req.params, err = decodeObject(raw); err != nil {
			if req.isNotification() {
				return req, nil // never answered, and no notification needs params
			}
			return nil, NewJSONRPCError(req.respID(), ErrCodeInvalidParams, "Invalid params")
		}
	}
	return req, nil
}

// checkEnvelope validates the per-request _meta envelope and records the
// declared version on req. A request without a declared version is legacy
// traffic and always passes.
//
// An unknown version is a hard error except on server/discover, the
// compatibility probe that advertises what this server speaks.
func (r *request) checkEnvelope() *JSONRPCError {
	raw, ok := r.params["_meta"]
	if !ok || isEmptyArray(raw) {
		return nil
	}
	fail := func(msg string) *JSONRPCError {
		return NewJSONRPCError(r.respID(), ErrCodeInvalidParams, "Invalid params: "+msg)
	}
	meta, err := decodeObject(raw)
	if err != nil {
		return fail("_meta must be an object")
	}
	rawVer, ok := meta[metaKeyProtocolVersion]
	if !ok {
		return nil
	}
	if json.Unmarshal(rawVer, &r.version) != nil || r.version == "" {
		return fail("_meta " + metaKeyProtocolVersion + " must be a non-empty string")
	}
	if !isSupportedProtocolVersion(r.version) {
		if r.method == "server/discover" {
			return nil
		}
		return unsupportedVersionError(r.respID(), r.version)
	}
	if r.version != ProtocolVersion20260728 {
		return nil
	}
	if caps, err := decodeObject(meta[metaKeyClientCapabilities]); (err != nil || caps == nil) && !r.isNotification() {
		return fail("_meta " + metaKeyClientCapabilities + " must be an object")
	}
	r.modern = true
	return nil
}
