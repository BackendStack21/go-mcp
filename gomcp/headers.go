package gomcp

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MCP HTTP headers (SEP-2243). A 2026-07-28 request mirrors its method,
// target name, and selected arguments into headers so gateways can route and
// authorize without parsing the body. That only holds if the server rejects
// requests whose headers and body disagree.
const (
	headerProtocolVersion = "Mcp-Protocol-Version"
	headerSessionID       = "Mcp-Session-Id"
	headerMethod          = "Mcp-Method"
	headerName            = "Mcp-Name"
	headerParamPrefix     = "Mcp-Param-"

	base64Prefix = "=?base64?"
	base64Suffix = "?="

	schemaHeaderKey = "x-mcp-header"
	maxSafeInteger  = 1<<53 - 1

	// Clients walk schemas supplied by servers they need not trust. These
	// limits keep the cost proportional to the schema's size.
	maxHeaderDepth  = 64
	maxParamHeaders = 256
	maxSchemaErrors = 8
)

// nameParam is the param that Mcp-Name mirrors for method ("" for none).
func nameParam(method string) string {
	switch method {
	case "tools/call", "prompts/get":
		return "name"
	case "resources/read":
		return "uri"
	}
	return ""
}

// encodeHeaderValue makes s safe as an HTTP field value. Anything other than
// plain printable ASCII without surrounding whitespace is Base64-wrapped, as
// is a literal value that already looks wrapped.
func encodeHeaderValue(s string) string {
	safe := strings.TrimSpace(s) == s && !(strings.HasPrefix(s, base64Prefix) && strings.HasSuffix(s, base64Suffix))
	for i := 0; safe && i < len(s); i++ {
		safe = s[i] >= 0x20 && s[i] <= 0x7e
	}
	if safe {
		return s
	}
	return base64Prefix + base64.StdEncoding.EncodeToString([]byte(s)) + base64Suffix
}

// decodeHeaderValue reverses encodeHeaderValue. ok is false when the Base64
// wrapper holds something that is not strict Base64 of valid UTF-8.
func decodeHeaderValue(v string) (s string, ok bool) {
	enc, wrapped := strings.CutPrefix(v, base64Prefix)
	if !wrapped {
		return v, true
	}
	if enc, wrapped = strings.CutSuffix(enc, base64Suffix); !wrapped {
		return v, true
	}
	b, err := base64.StdEncoding.Strict().DecodeString(enc)
	if err != nil || !utf8.Valid(b) || strings.ContainsAny(enc, "\r\n") {
		return "", false
	}
	return string(b), true
}

// paramHeader binds one tool argument to its Mcp-Param-* header.
type paramHeader struct {
	path    []string // property names from the arguments root
	name    string
	integer bool
	// uncheckable marks a header whose annotation is invalid, or which several
	// arguments claim. A request must not carry it, since a gateway might
	// trust what this server cannot verify.
	uncheckable bool
}

// errUnsendable reports an argument with no header form.
var errUnsendable = errors.New("must be a string, a boolean, or an integer within ±(2^53-1), because the tool sends it in a header")

// paramHeadersFromSchema collects the x-mcp-header annotations of an input
// schema, one binding per header. An invalid annotation is an error: the spec
// has clients refuse such a tool, since the header could not be relied on.
// The bindings are returned regardless, so one typo does not disarm a
// server's other checks. An untrusted schema is subject to limits.
func paramHeadersFromSchema(schema any, untrusted bool) ([]paramHeader, error) {
	b, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	var root any
	if err := json.Unmarshal(b, &root); err != nil {
		return nil, err
	}
	// Search a fresh encoding: a raw schema may spell the key with escapes.
	if b, err = json.Marshal(root); err != nil || !strings.Contains(string(b), schemaHeaderKey) {
		return nil, err
	}
	w := schemaWalker{limited: untrusted}
	w.walk(root, nil, true)

	// One binding per header. A sound annotation wins over misplaced copies
	// for the same argument, but two arguments cannot share a header.
	sort.SliceStable(w.found, func(i, j int) bool {
		a, b := w.found[i], w.found[j]
		if an, bn := strings.ToLower(a.name), strings.ToLower(b.name); an != bn {
			return an < bn
		}
		return !a.uncheckable && b.uncheckable
	})
	var out []paramHeader
	for _, h := range w.found {
		last := len(out) - 1
		if last < 0 || !strings.EqualFold(out[last].name, h.name) {
			out = append(out, h)
		} else if !h.uncheckable || !slices.Equal(out[last].path, h.path) {
			out[last].uncheckable = true
			w.fail("duplicate %s %q", schemaHeaderKey, h.name)
		}
	}
	return out, errors.Join(w.errs...)
}

// schemaWalker gathers annotations from a decoded JSON Schema.
type schemaWalker struct {
	limited bool // give up at the max* limits
	found   []paramHeader
	errs    []error
}

// fail records a problem. The first few are enough, and keeping them all
// would let a large schema produce far larger errors.
func (w *schemaWalker) fail(format string, args ...any) {
	if len(w.errs) < maxSchemaErrors {
		w.errs = append(w.errs, fmt.Errorf(format, args...))
	}
}

// walk visits a schema node. reachable is true only along a chain of
// "properties" keywords from the root, the one place annotations may appear.
func (w *schemaWalker) walk(node any, path []string, reachable bool) {
	if w.limited && len(w.errs) >= maxSchemaErrors {
		return
	}
	if list, ok := node.([]any); ok {
		for _, n := range list {
			w.walk(n, path, false)
		}
		return
	}
	schema, ok := node.(map[string]any)
	if !ok {
		return
	}
	if raw, ok := schema[schemaHeaderKey]; ok {
		name, _ := raw.(string)
		typ, _ := schema["type"].(string)
		sound := false
		switch {
		case w.limited && len(w.found) >= maxParamHeaders:
			w.fail("more than %d %s annotations", maxParamHeaders, schemaHeaderKey)
			return
		case !reachable || len(path) == 0:
			w.fail("%s is only allowed on properties reachable through \"properties\" alone", schemaHeaderKey)
		case !isHeaderToken(name):
			w.fail("property %q: invalid %s name %q", strings.Join(path, "."), schemaHeaderKey, name)
		case typ != "string" && typ != "integer" && typ != "boolean":
			w.fail("property %q: %s requires type string, integer, or boolean", strings.Join(path, "."), schemaHeaderKey)
		default:
			sound = true
		}
		if isHeaderToken(name) {
			w.found = append(w.found, paramHeader{path: path, name: name, integer: typ == "integer", uncheckable: !sound})
		}
	}
	for key, v := range schema {
		switch key {
		case "default", "const", "enum", "examples":
			continue // data, not schemas
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
			subs, _ := v.(map[string]any)
			tooDeep := len(path) >= maxHeaderDepth && len(subs) > 0
			if tooDeep {
				w.fail("properties nested more than %d deep in a schema that uses %s", maxHeaderDepth, schemaHeaderKey)
				if w.limited {
					return
				}
			}
			for name, sub := range subs {
				if tooDeep { // the path stops growing, so nothing below is sound
					w.walk(sub, path, false)
					continue
				}
				subPath := append(append([]string(nil), path...), name)
				w.walk(sub, subPath, reachable && key == "properties")
			}
		default:
			w.walk(v, path, false)
		}
	}
}

// isHeaderToken reports whether s is an RFC 9110 token (1*tchar).
func isHeaderToken(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		alnum := c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !alnum && !strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)) {
			return false
		}
	}
	return s != ""
}

// lookup finds the bound argument. Absent and null are both "not sent".
func (h paramHeader) lookup(args map[string]any) any {
	var v any = args
	for _, key := range h.path {
		obj, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = obj[key]
	}
	return v
}

// headerString is the header form of a decoded JSON primitive. ok is false
// for values with none: composites, fractions, and integers beyond 2^53-1,
// which JSON peers do not agree on.
func headerString(v any) (s string, ok bool) {
	switch v := v.(type) {
	case string:
		return v, true
	case bool:
		return strconv.FormatBool(v), true
	case float64:
		if v == math.Trunc(v) && math.Abs(v) <= maxSafeInteger {
			return strconv.FormatInt(int64(v), 10), true
		}
	}
	return "", false
}

// matches compares a decoded header value with the body's argument. Integers
// compare numerically, so "42.0" equals 42.
func (h paramHeader) matches(header string, arg any) bool {
	want, ok := headerString(arg)
	if !ok {
		return false
	}
	if n, isNum := arg.(float64); isNum && h.integer && strings.Trim(header, "0123456789.-") == "" {
		f, err := strconv.ParseFloat(header, 64)
		return err == nil && f == n
	}
	return header == want
}

// singleHeader returns a header that must not repeat: with two values, this
// server and a gateway in front of it could each pick a different one.
func singleHeader(h http.Header, name string) (value string, present bool, err error) {
	switch vals := h.Values(name); len(vals) {
	case 0:
		return "", false, nil
	case 1:
		return vals[0], true, nil
	default:
		return "", false, fmt.Errorf("%s must not be repeated", name)
	}
}

// checkHTTPHeaders cross-checks the MCP headers of a POST with its body. Call
// it after checkEnvelope. A non-nil result is answered with HTTP 400.
//
// Only 2026-07-28 requests must carry the headers, but any request that does
// carry one must not contradict it: otherwise omitting the version would be
// enough to show a gateway one call and this server another.
func (s *Server) checkHTTPHeaders(h http.Header, req *request) *JSONRPCError {
	mismatch := func(err error) *JSONRPCError {
		return NewJSONRPCError(req.respID(), ErrCodeHeaderMismatch, "Header mismatch: "+err.Error())
	}
	ver, hasVer, err := singleHeader(h, headerProtocolVersion)
	if err != nil {
		return mismatch(err)
	}

	required := req.modern && !req.isNotification()
	switch {
	case !hasVer && required:
		return mismatch(fmt.Errorf("missing required header %s", headerProtocolVersion))
	case !hasVer: // legacy client, or initialize
	case req.version != "" && ver != req.version:
		return mismatch(fmt.Errorf("%s does not match the version in _meta", headerProtocolVersion))
	case req.version == "" && ver == ProtocolVersion20260728 && !req.isNotification():
		return NewJSONRPCError(req.respID(), ErrCodeInvalidParams,
			"Invalid params: missing required _meta "+metaKeyProtocolVersion)
	case req.version == "" && req.method != "initialize" && !s.acceptsVersionHeader(ver):
		return unsupportedVersionError(req.respID(), ver)
	}

	method, hasMethod, err := singleHeader(h, headerMethod)
	switch {
	case err != nil:
		return mismatch(err)
	case !hasMethod && required:
		return mismatch(fmt.Errorf("missing required header %s", headerMethod))
	case hasMethod && method != req.method: // compared raw: only names and params may be Base64
		return mismatch(fmt.Errorf("%s does not match the request body", headerMethod))
	}
	key := nameParam(req.method)
	if key == "" {
		return nil
	}
	target, err := req.str(key)
	if _, present := req.params[key]; !present || err != nil {
		return nil // dispatch reports the bad params
	}
	if err := checkValueHeader(h, headerName, required, func(v string) bool { return v == target }); err != nil {
		return mismatch(err)
	}
	if req.method == "tools/call" {
		if err := s.checkParamHeaders(h, target, req, required); err != nil {
			return mismatch(err)
		}
	}
	return nil
}

// acceptsVersionHeader also allows a version configured with
// SetProtocolVersion, since initialize may have handed that one out.
func (s *Server) acceptsVersionHeader(v string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return isSupportedProtocolVersion(v) || v == s.protocolVer
}

func (s *Server) checkParamHeaders(h http.Header, tool string, req *request, required bool) error {
	s.mu.RLock()
	bindings := s.tools[tool].paramHeaders
	s.mu.RUnlock()
	if len(bindings) == 0 {
		return nil
	}
	args, err := req.arguments()
	if err != nil {
		return nil // dispatch reports the bad params
	}
	for _, b := range bindings {
		arg := b.lookup(args)
		if arg == nil || b.uncheckable {
			if len(h.Values(headerParamPrefix+b.name)) > 0 {
				if b.uncheckable {
					return fmt.Errorf("%s has an invalid annotation and cannot be checked", headerParamPrefix+b.name)
				}
				return fmt.Errorf("unexpected %s for an absent argument", headerParamPrefix+b.name)
			}
			continue
		}
		if err := checkValueHeader(h, headerParamPrefix+b.name, required, func(v string) bool { return b.matches(v, arg) }); err != nil {
			return err
		}
	}
	return nil
}

// checkValueHeader requires name to be well-encoded, not repeated, and equal
// to the body's value; required says whether it may be missing.
func checkValueHeader(h http.Header, name string, required bool, matches func(string) bool) error {
	raw, present, err := singleHeader(h, name)
	if err != nil {
		return err
	}
	if !present && !required {
		return nil
	}
	if !present {
		return fmt.Errorf("missing required header %s", name)
	}
	v, ok := decodeHeaderValue(raw)
	if !ok {
		return fmt.Errorf("%s has an invalid Base64 value", name)
	}
	if !matches(v) {
		return fmt.Errorf("%s does not match the request body", name)
	}
	return nil
}

// setRequestHeaders mirrors a 2026-07-28 request into its headers (client
// side). bindings are the called tool's, if known.
func setRequestHeaders(h http.Header, method string, params map[string]any, bindings []paramHeader) error {
	h.Set(headerProtocolVersion, ProtocolVersion20260728)
	h.Set(headerMethod, method)
	if key := nameParam(method); key != "" {
		name, _ := params[key].(string)
		h.Set(headerName, encodeHeaderValue(name))
	}
	if len(bindings) == 0 {
		return nil
	}
	// Normalize Go values (ints, named types) to their JSON form first.
	b, err := json.Marshal(params["arguments"])
	if err != nil {
		return err
	}
	var args map[string]any
	if err := json.Unmarshal(b, &args); err != nil {
		return errors.New("arguments must be an object")
	}
	for _, bind := range bindings {
		arg := bind.lookup(args)
		if arg == nil {
			continue // not sent
		}
		v, ok := headerString(arg)
		if !ok { // the server would refuse the call without saying why
			return fmt.Errorf("argument %q %w", strings.Join(bind.path, "."), errUnsendable)
		}
		h.Set(headerParamPrefix+bind.name, encodeHeaderValue(v))
	}
	return nil
}
