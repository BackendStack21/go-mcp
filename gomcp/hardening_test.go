package gomcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// serve feeds lines to a fresh stdio loop and returns the response lines.
func serve(t *testing.T, srv *Server, lines ...string) []string {
	t.Helper()
	var out bytes.Buffer
	if err := srv.RunWithIO(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
}

// modernReq builds a 2026-07-28 request; params is the body of the params
// object without braces.
func modernReq(method, params string) string {
	if params != "" {
		params += ","
	}
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":{%s"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`, method, params)
}

func okTool(name string, schema any) Tool {
	return Tool{Name: name, InputSchema: schema, Handler: func(context.Context, map[string]any) (string, error) { return "ok", nil }}
}

func TestRequestIDHandling(t *testing.T) {
	srv := NewServer("id", "1")
	for in, want := range map[string]string{
		`9007199254740993`: `{"jsonrpc":"2.0","id":9007199254740993,"result":{}}`,
		`"a"`:              `{"jsonrpc":"2.0","id":"a","result":{}}`,
		`null`:             `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`,
		`{"a":1}`:          `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`,
		`true`:             `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`,
	} {
		got := serve(t, srv, `{"jsonrpc":"2.0","id":`+in+`,"method":"ping"}`)
		if len(got) != 1 || got[0] != want {
			t.Errorf("id %s: %q", in, got)
		}
	}
}

func TestMessageClassification(t *testing.T) {
	srv := NewServer("m", "1")
	for in, want := range map[string]string{
		`{"jsonrpc":"2.0","id":1,"result":{}}`:                         "", // a response is never answered
		`{"jsonrpc":"2.0","id":null,"error":{"code":1,"message":"x"}}`: "",
		`{"jsonrpc":"2.0","method":"notifications/x","params":[1]}`:    "",
		`null`:                           "-32600",
		`{"jsonrpc":"1.0","method":"x"}`: "-32600",
		`{"jsonrpc":"2.0","id":1,"METHOD":"ping"}`:                                            "-32600", // keys are case-sensitive
		`{"jsonrpc":"2.0","id":1,"method":"nope","METHOD":"ping"}`:                            "-32601",
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":[1]}`:                         "-32602",
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":[ ]}`:                         `"tools":[]`, // PHP's empty map
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":[]}}`:                `"tools":[]`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"cursor":1}}`:                "-32602",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`:                                      "-32602",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"x","arguments":[]}}`: "-32602",
	} {
		got := strings.Join(serve(t, srv, in), "\n")
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}

func TestSchemaEncoding(t *testing.T) {
	type extended struct {
		InputSchema
		AdditionalProperties bool `json:"additionalProperties"`
	}
	const empty = `{"type":"object","properties":{}}`
	for want, schema := range map[string]any{
		empty: nil,
		`{"type":"object","properties":{},"required":["a"]}`:             &InputSchema{Required: []string{"a"}},
		`{"type":"object","properties":{},"additionalProperties":false}`: extended{InputSchema: InputSchema{Type: "object", Properties: map[string]Property{}}},
		`{"$ref":"#/x"}`: map[string]any{"$ref": "#/x"},
	} {
		srv := NewServer("s", "1")
		srv.AddTool(Tool{Name: "t", InputSchema: schema, OutputSchema: InputSchema{}})
		got := serve(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)[0]
		if !strings.Contains(got, `"inputSchema":`+want) || !strings.Contains(got, `"outputSchema":`+empty) {
			t.Errorf("%T: %s", schema, got)
		}
	}
}

func TestErrorsDoNotAmplifyInput(t *testing.T) {
	srv := NewServer("e", "1")
	huge := strings.Repeat("<", 1<<20)
	for _, in := range []string{
		`{"jsonrpc":"2.0","id":"` + huge + `","method":"ping"}`,
		`{"jsonrpc":"2.0","id":1,"method":"` + huge + `"}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + huge + `"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"` + huge + `"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"` + huge + `"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"` + huge + `"}}}`,
	} {
		if got := strings.Join(serve(t, srv, in), ""); got == "" || len(got) > 8192 {
			t.Errorf("%.60s: %d bytes back", in, len(got))
		}
	}
}

func TestNullAndMistypedArguments(t *testing.T) {
	srv := NewServer("n", "1")
	var got map[string]any
	srv.AddTool(Tool{
		Name: "t",
		// A pointer is enforced just like a value.
		InputSchema: &InputSchema{Properties: map[string]Property{"n": {Type: "integer"}, "r": {Type: "string"}}, Required: []string{"r"}},
		Handler:     func(_ context.Context, args map[string]any) (string, error) { got = args; return "ran", nil },
	})
	srv.AddPrompt(Prompt{
		Name:      "p",
		Arguments: []PromptArg{{Name: "a"}},
		Handler:   func(_ context.Context, args map[string]any) ([]PromptMessage, error) { got = args; return nil, nil },
	})
	for _, tc := range []struct{ method, params, want string }{
		{"tools/call", `"name":"t","arguments":{"r":"x","n":null}`, "ran"},
		{"tools/call", `"name":"t","arguments":{"r":"x","n":"1"}`, "must be of type integer"},
		{"tools/call", `"name":"t","arguments":{"r":null}`, "missing required"},
		{"prompts/get", `"name":"p","arguments":{"a":null}`, `"messages"`},
		{"prompts/get", `"name":"p","arguments":{"a":5}`, "-32602"},
	} {
		got = nil
		out := strings.Join(serve(t, srv, `{"jsonrpc":"2.0","id":1,"method":"`+tc.method+`","params":{`+tc.params+`}}`), "")
		if !strings.Contains(out, tc.want) {
			t.Errorf("%s: %s, want %s", tc.params, out, tc.want)
		}
		for k, v := range got {
			if v == nil {
				t.Errorf("%s: handler saw a null %q", tc.params, k)
			}
		}
	}
}

// null is a legitimate value wherever the declared type does not exclude it.
func TestNullWhereAllowed(t *testing.T) {
	s := InputSchema{Properties: map[string]Property{"n": {Type: "null"}, "any": {}, "opt": {}}, Required: []string{"n", "any", "undeclared"}}
	args := map[string]any{"n": nil, "any": nil, "undeclared": nil, "opt": nil}
	if err := s.validate(args); err != nil || len(args) != 4 {
		t.Errorf("%v, left %v", err, args)
	}
	if err := s.validate(map[string]any{"n": 1.0, "any": nil, "undeclared": nil}); err == nil {
		t.Error("a number is not null")
	}
	if err := s.validate(map[string]any{"n": nil, "any": nil}); err == nil {
		t.Error("an absent argument is still missing")
	}
}

func TestInitializeNeverNegotiatesModern(t *testing.T) {
	srv := NewServer("i", "1")
	for req, want := range map[string]string{
		"2025-06-18": "2025-06-18",
		"2026-07-28": "2025-11-25",
		"2099-01-01": "2025-11-25",
	} {
		got := serve(t, srv, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+req+`"}}`)
		if len(got) != 1 || !strings.Contains(got[0], `"protocolVersion":"`+want+`"`) {
			t.Errorf("%s: %q", req, got)
		}
	}
}

func TestModernDispatch(t *testing.T) {
	srv := NewServer("d", "1")
	for _, m := range []string{"initialize", "ping", "notifications/initialized", "nope"} {
		if got := serve(t, srv, modernReq(m, "")); len(got) != 1 || !strings.Contains(got[0], "-32601") {
			t.Errorf("%s: %q", m, got)
		}
	}
	if got := serve(t, srv, modernReq("tools/call", `"name":"nope"`)); !strings.Contains(got[0], "-32602") {
		t.Errorf("unknown tool: %q", got)
	}
}

func TestWireShapesAreSpecValid(t *testing.T) {
	srv := NewServer("w", "1")
	srv.AddTool(okTool("bare", InputSchema{Type: "object"}))
	srv.AddTool(okTool("nil", nil))
	shared := []PromptMessage{{Role: "user", Content: "hi"}}
	srv.AddPrompt(Prompt{Name: "p", Arguments: []PromptArg{{Name: "a", Required: true}},
		Handler: func(context.Context, map[string]any) ([]PromptMessage, error) { return shared, nil }})
	srv.AddPrompt(Prompt{Name: "none",
		Handler: func(context.Context, map[string]any) ([]PromptMessage, error) { return nil, nil }})

	got := serve(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"prompts/get","params":{"name":"p","arguments":{"a":"x"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"p"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"prompts/get","params":{"name":"none"}}`)
	for i, want := range []string{
		`{"tools":[{"name":"bare","inputSchema":{"type":"object","properties":{}}},{"name":"nil","inputSchema":{"type":"object","properties":{}}}]}`,
		`"content":{"text":"hi","type":"text"}`,
		`"code":-32602,"message":"Invalid params: missing required argument \"a\""`,
		`{"messages":[]}`,
	} {
		if !strings.Contains(got[i], want) {
			t.Errorf("response %d = %s, want %s", i+1, got[i], want)
		}
	}
	if shared[0].Content != "hi" {
		t.Error("the handler's slice was modified")
	}
}

func TestStructuredContent(t *testing.T) {
	for _, tc := range []struct{ out, legacy, modern string }{
		{`{"a":1}`, `"structuredContent":{"a":1}`, `"structuredContent":{"a":1}`},
		{`[1]`, "", `"structuredContent":[1]`},
		{`plain`, "", ""},
		{``, "", ""},
	} {
		srv := NewServer("s", "1")
		srv.AddTool(Tool{Name: "t", OutputSchema: map[string]any{"type": "object"},
			Handler: func(context.Context, map[string]any) (string, error) { return tc.out, nil }})
		got := serve(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t"}}`, modernReq("tools/call", `"name":"t"`))
		for i, want := range []string{tc.legacy, tc.modern} {
			if has := strings.Contains(got[i], "structuredContent"); has != (want != "") || !strings.Contains(got[i], want) {
				t.Errorf("output %q, response %d: %s", tc.out, i, got[i])
			}
		}
	}
}

func TestToolArgumentValidation(t *testing.T) {
	srv := NewServer("v", "1")
	srv.AddTool(okTool("t", InputSchema{
		Properties: map[string]Property{"s": {Type: "string"}, "i": {Type: "integer"}, "n": {Type: "number"},
			"b": {Type: "boolean"}, "a": {Type: "array"}, "o": {Type: "object"}, "x": {Type: "custom"}},
		Required: []string{"s"},
	}))
	for args, want := range map[string]string{
		`{"s":"x","i":3,"n":1.5,"b":true,"a":[],"o":{},"x":1,"extra":1}`: "ok",
		`{"s":"x","i":3.0,"b":null}`:                                     "ok",
		`{}`:                                                             `missing required argument \"s\"`,
		`{"s":null}`:                                                     `missing required argument \"s\"`,
		`{"s":1}`:                                                        `argument \"s\" must be of type string`,
		`{"s":"x","i":1.5}`:                                              `must be of type integer`,
		`{"s":"x","n":"1"}`:                                              `must be of type number`,
		`{"s":"x","b":0}`:                                                `must be of type boolean`,
		`{"s":"x","a":{}}`:                                               `must be of type array`,
		`{"s":"x","o":[]}`:                                               `must be of type object`,
	} {
		got := serve(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":`+args+`}}`)[0]
		if !strings.Contains(got, want) || strings.Contains(got, `"isError":true`) != (want != "ok") {
			t.Errorf("%s: %s", args, got)
		}
	}
}

// A result with no JSON form used to end the dispatch loop.
func TestUnencodableResultKeepsServing(t *testing.T) {
	srv := NewServer("u", "1")
	srv.AddPrompt(Prompt{Name: "p", Handler: func(context.Context, map[string]any) ([]PromptMessage, error) {
		return []PromptMessage{{Role: "user", Content: make(chan int)}}, nil
	}})
	got := serve(t, srv, `{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"p"}}`, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if len(got) != 2 || !strings.Contains(got[0], `"id":1,"error":{"code":-32603`) || !strings.Contains(got[1], `"id":2`) {
		t.Fatalf("got %q", got)
	}
}

func TestCacheScopeDefaults(t *testing.T) {
	for _, tc := range []struct {
		scope string
		setup func(*Server)
		want  string
	}{
		{"", func(*Server) {}, "public"},
		{"", func(s *Server) { s.SetAuthToken("k") }, "private"},
		{"", func(s *Server) { s.SetAuthFunc(func(*http.Request) bool { return true }) }, "private"},
		{"public", func(s *Server) { s.SetAuthToken("k") }, "public"},
		{"Private", func(*Server) {}, "private"},
	} {
		srv := NewServer("c", "1")
		srv.CacheScope = tc.scope
		tc.setup(srv)
		if got := srv.cacheScope(); got != tc.want {
			t.Errorf("CacheScope %q: got %q, want %q", tc.scope, got, tc.want)
		}
	}
}

// --- HTTP server ---

func post(t *testing.T, h http.Handler, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// The body used to go through the stdio line loop, so pretty-printed JSON
// failed and one POST could smuggle in several messages.
func TestHTTPBodyIsOneMessage(t *testing.T) {
	h := NewServer("b", "1").Handler()
	if w := post(t, h, "{\n \"jsonrpc\": \"2.0\",\n \"id\": 1,\n \"method\": \"ping\"\n}\n"); w.Body.String() != `{"jsonrpc":"2.0","id":1,"result":{}}`+"\n" {
		t.Errorf("pretty-printed: %s", w.Body)
	}
	for _, body := range []string{testPing + "\n" + testPing, ""} {
		if w := post(t, h, body); strings.Count(w.Body.String(), "jsonrpc") != 1 || !strings.Contains(w.Body.String(), "-32700") {
			t.Errorf("%q: %d %s", body, w.Code, w.Body)
		}
	}
	srv := NewServer("cap", "1")
	srv.MaxRequestBytes = int64(len(testPing))
	if w := post(t, srv.Handler(), testPing); !strings.Contains(w.Body.String(), `"result"`) {
		t.Errorf("body of exactly the maximum size: %s", w.Body)
	}
}

func TestHTTPModernHeaders(t *testing.T) {
	srv := NewServer("h", "1")
	srv.AddTool(okTool("t", InputSchema{Properties: map[string]Property{
		"region": {Type: "string", Header: "Region"}, "n": {Type: "integer", Header: "N"}}}))
	srv.AddTool(okTool("né", nil))
	h := srv.Handler()

	const ver, m, n = "MCP-Protocol-Version", "Mcp-Method", "Mcp-Name"
	const v26 = ProtocolVersion20260728
	list := modernReq("tools/list", "")
	call := modernReq("tools/call", `"name":"t"`)
	region := modernReq("tools/call", `"name":"t","arguments":{"region":"eu","n":42}`)
	legacy := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	legacyCall := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":{"region":"eu"}}}`
	note := `{"jsonrpc":"2.0","method":"notifications/x"}`

	for _, tc := range []struct {
		name, body string
		headers    []string
		status     int
		want       string
	}{
		{"valid list", list, []string{ver, v26, m, "tools/list"}, 200, `"resultType":"complete"`},
		{"missing version", list, []string{m, "tools/list"}, 400, "-32020"},
		{"version mismatch", list, []string{ver, "2025-11-25", m, "tools/list"}, 400, "-32020"},
		{"repeated version", list, []string{ver, v26, ver, v26, m, "tools/list"}, 400, "-32020"},
		{"missing method", list, []string{ver, v26}, 400, "-32020"},
		{"method mismatch", call, []string{ver, v26, m, "tools/list", n, "t"}, 400, "-32020"},
		{"method is case-sensitive", list, []string{ver, v26, m, "Tools/List"}, 400, "-32020"},
		{"method is never Base64", list, []string{ver, v26, m, "=?base64?dG9vbHMvbGlzdA==?="}, 400, "-32020"},
		{"repeated method", list, []string{ver, v26, m, "tools/list", m, "tools/call"}, 400, "-32020"},

		{"valid call", call, []string{ver, v26, m, "tools/call", n, "t"}, 200, `"ok"`},
		{"missing name", call, []string{ver, v26, m, "tools/call"}, 400, "-32020"},
		{"name mismatch", call, []string{ver, v26, m, "tools/call", n, "safe"}, 400, "-32020"},
		{"encoded name", modernReq("tools/call", `"name":"né"`), []string{ver, v26, m, "tools/call", n, encodeHeaderValue("né")}, 200, `"ok"`},
		{"bad base64 name", call, []string{ver, v26, m, "tools/call", n, "=?base64?!?="}, 400, "-32020"},

		{"valid params", region, []string{ver, v26, m, "tools/call", n, "t", "Mcp-Param-Region", "eu", "Mcp-Param-N", "42.0"}, 200, `"ok"`},
		{"missing param", region, []string{ver, v26, m, "tools/call", n, "t", "Mcp-Param-N", "42"}, 400, "-32020"},
		{"param mismatch", region, []string{ver, v26, m, "tools/call", n, "t", "Mcp-Param-Region", "us", "Mcp-Param-N", "42"}, 400, "-32020"},
		{"param without argument", call, []string{ver, v26, m, "tools/call", n, "t", "Mcp-Param-Region", "eu"}, 400, "-32020"},

		{"bad params found while handling", modernReq("tools/list", `"cursor":7`), []string{ver, v26, m, "tools/list"}, 200, "-32602"},
		{"errors are never SSE", modernReq("nope", ""), []string{ver, v26, m, "nope", "Accept", "text/event-stream"}, 404, `{"jsonrpc"`},
		{"unknown method", modernReq("nope", ""), []string{ver, v26, m, "nope"}, 404, "-32601"},
		{"parse error", `{`, []string{ver, v26}, 400, "-32700"},
		{"missing _meta", legacy, []string{ver, v26, m, "tools/list"}, 400, "-32602"},
		{"notification", note, []string{ver, v26}, 202, ""},
		{"notification method mismatch", note, []string{ver, v26, m, "x"}, 400, "-32020"},

		{"legacy without header", legacy, nil, 200, `"tools"`},
		{"legacy with header", legacy, []string{ver, "2025-06-18"}, 200, `"tools"`},
		{"legacy unsupported header", legacy, []string{ver, "1999-01-01"}, 400, "-32022"},
		{"legacy with contradicting Mcp-Method", legacy, []string{ver, "2025-11-25", m, "x"}, 400, `-32020`},
		{"contradicting Mcp-Method without any version", legacy, []string{m, "x"}, 400, `-32020`},
		{"contradicting Mcp-Name without any version", legacyCall, []string{n, "safe"}, 400, `-32020`},
		{"contradicting Mcp-Param without any version", legacyCall, []string{"Mcp-Param-Region", "us"}, 400, `-32020`},
		{"legacy with agreeing headers", legacyCall, []string{m, "tools/call", n, "t", "Mcp-Param-Region", "eu"}, 200, `"ok"`},
		{"initialize negotiates regardless", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, []string{ver, "2099-01-01"}, 200, "2025-11-25"},
		{"legacy unknown method", `{"jsonrpc":"2.0","id":1,"method":"nope"}`, nil, 200, "-32601"},
	} {
		w := post(t, h, tc.body, tc.headers...)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s: %d %s, want %d %s", tc.name, w.Code, w.Body, tc.status, tc.want)
		}
	}
}

// initialize hands out the configured version, so the next request, which has
// to repeat it in a header, must be accepted.
func TestHTTPConfiguredVersionHeader(t *testing.T) {
	srv := NewServer("v", "1")
	srv.SetProtocolVersion("2025-99-99")
	if w := post(t, srv.Handler(), testPing, "MCP-Protocol-Version", "2025-99-99"); w.Code != 200 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestHTTPBearerScheme(t *testing.T) {
	srv := NewServer("a", "1")
	srv.SetAuthToken("k")
	for authz, want := range map[string]int{
		"Bearer k": 200, "bearer k": 200, "Bearer K": 401, "Bearer": 401, "Basic k": 401, "Bearerk": 401, "k": 401, "Bearer k ": 401,
	} {
		if w := post(t, srv.Handler(), testPing, "Authorization", authz); w.Code != want {
			t.Errorf("%q: %d, want %d", authz, w.Code, want)
		}
	}
}

// --- header encoding and annotations ---

func TestHeaderValueRoundTrip(t *testing.T) {
	for _, s := range []string{"", "plain", "a b", " lead", "trail\t", "né", "a\r\nX-Evil: 1", "=?base64?eA==?=", "=?base64?", "\x7f"} {
		enc := encodeHeaderValue(s)
		if strings.ContainsAny(enc, "\r\n") {
			t.Errorf("%q encodes to a raw newline", s)
		}
		if got, ok := decodeHeaderValue(enc); !ok || got != s {
			t.Errorf("%q -> %q -> %q, %v", s, enc, got, ok)
		}
	}
	for _, bad := range []string{"=?base64?!?=", "=?base64?eA?=", "=?base64?/w==?="} {
		if _, ok := decodeHeaderValue(bad); ok {
			t.Errorf("%q should not decode", bad)
		}
	}
}

func TestParamHeadersFromSchema(t *testing.T) {
	for _, tc := range []struct {
		schema string
		want   string // header names, or "error"
	}{
		{`{"type":"object"}`, ""},
		{`{"properties":{"a":{"type":"string","x-mcp-header":"A"},"o":{"type":"object","properties":{"b":{"type":"boolean","x-mcp-header":"B"}}}}}`, "A B"},
		{`{"properties":{"x-mcp-header":{"type":"string"}}}`, ""}, // a property of that name
		{`{"properties":{"a":{"type":"object","default":{"x-mcp-header":"A"}}}}`, ""},
		{`{"x-mcp-header":"A","type":"string"}`, "error"},
		{`{"properties":{"a":{"type":"number","x-mcp-header":"A"}}}`, "error"},
		{`{"properties":{"a":{"type":"string","x-mcp-header":""}}}`, "error"},
		{`{"properties":{"a":{"type":"string","x-mcp-header":"A B"}}}`, "error"},
		{`{"properties":{"a":{"type":"string","x-mcp-header":"A"},"b":{"type":"string","x-mcp-header":"a"}}}`, "error"},
		{`{"properties":{"a":{"type":"array","items":{"type":"string","x-mcp-header":"A"}}}}`, "error"},
		{`{"anyOf":[{"properties":{"a":{"type":"string","x-mcp-header":"A"}}}]}`, "error"},
	} {
		hs, err := paramHeadersFromSchema(json.RawMessage(tc.schema))
		names := []string{}
		for _, h := range hs {
			names = append(names, h.name)
		}
		got := strings.Join(names, " ")
		if err != nil {
			got = "error"
		}
		if got != tc.want {
			t.Errorf("%s: got %q (%v), want %q", tc.schema, got, err, tc.want)
		}
	}
}

// An invalid annotation, wherever it is, makes the tool unavailable where
// headers count, rather than leaving some of them unchecked.
func TestInvalidAnnotationFailsClosed(t *testing.T) {
	const region = `"region":{"type":"string","x-mcp-header":"Region"}`
	for name, schema := range map[string]string{
		"type":       `{"properties":{` + region + `,"n":{"type":"number","x-mcp-header":"N"}}}`,
		"duplicate":  `{"properties":{` + region + `,"b":{"type":"string","x-mcp-header":"region"}}}`,
		"anyOf":      `{"properties":{` + region + `},"anyOf":[{"properties":{` + region + `}}]}`,
		"$defs":      `{"properties":{` + region + `},"$defs":{"C":{"properties":{` + region + `}}}}`,
		"child":      `{"properties":{` + region + `},"additionalProperties":{"properties":{` + region + `}}}`,
		"too deep":   strings.Repeat(`{"properties":{"p":`, 70) + `{"properties":{` + region + `}}` + strings.Repeat(`}}`, 70),
		"escaped":    `{"properties":{"r":{"type":"number","x\u002dmcp-header":"R"}}}`,
		"root":       `{"x-mcp-header":"R"}`,
		"bad header": `{"properties":{"r":{"type":"string","x-mcp-header":"a b"}}}`,
	} {
		srv := NewServer("a", "1")
		srv.AddTool(okTool("t", json.RawMessage(schema)))
		modern := []string{"MCP-Protocol-Version", ProtocolVersion20260728, "Mcp-Method", "tools/call", "Mcp-Name", "t"}
		const legacy = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":{"region":"us"}}}`
		for _, tc := range []struct {
			body    string
			headers []string
			status  int
		}{
			{modernReq("tools/call", `"name":"t","arguments":{"region":"us"}`), modern, 400},
			{modernReq("tools/call", `"name":"t","arguments":{"region":"us"}`), append(modern[:6:6], "Mcp-Param-Region", "us"), 400},
			{legacy, []string{"Mcp-Param-Region", "us"}, 400},
			{legacy, nil, 200},
		} {
			if w := post(t, srv.Handler(), tc.body, tc.headers...); w.Code != tc.status {
				t.Errorf("%s: %v got %d %s", name, tc.headers, w.Code, w.Body)
			}
		}
	}
}

// Nothing else about a schema may switch the checks off.
func TestSoundAnnotationIsEnforced(t *testing.T) {
	for name, schema := range map[string]string{
		"escaped key": `{"properties":{"region":{"type":"string","x\u002dmcp-header":"Region"}}}`,
		"data": `{"properties":{"region":{"type":"string","x-mcp-header":"Region","example":{"x-mcp-header":"A"}}},
			"default":{"x-mcp-header":"B"},"dependentRequired":{"x-mcp-header":["b"]}}`,
		"huge number": `{"properties":{"region":{"type":"string","x-mcp-header":"Region"},"n":{"maximum":1e400}}}`,
	} {
		srv := NewServer("a", "1")
		srv.AddTool(okTool("t", json.RawMessage(schema)))
		for header, want := range map[string]int{"us": 200, "eu": 400} {
			w := post(t, srv.Handler(), modernReq("tools/call", `"name":"t","arguments":{"region":"us"}`),
				"MCP-Protocol-Version", ProtocolVersion20260728, "Mcp-Method", "tools/call", "Mcp-Name", "t", "Mcp-Param-Region", header)
			if w.Code != want {
				t.Errorf("%s: %q got %d %s", name, header, w.Code, w.Body)
			}
		}
	}
}

// A web page can point its own domain at 127.0.0.1 and call an open local
// server from the browser. Only the Host header gives it away.
func TestDNSRebinding(t *testing.T) {
	serve := func(configure func(*Server)) string {
		srv := NewServer("a", "1")
		srv.AddTool(okTool("t", nil))
		configure(srv)
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		return ts.URL
	}
	send := func(url, host string, headers ...string) (int, string) {
		t.Helper()
		r, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t"}}`))
		if err != nil {
			t.Fatal(err)
		}
		r.Host = host
		r.Header.Set("Content-Type", "application/json")
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	open := serve(func(*Server) {})
	for host, want := range map[string]int{
		"localhost": 200, "localhost:8080": 200, "LocalHost:1": 200,
		"127.0.0.1": 200, "127.0.0.1:8080": 200, "127.8.9.1": 200, "[::1]": 200, "[::1]:8080": 200,
		"evil.example": 403, "evil.example:8080": 403, "localhost.evil.example": 403,
		"127.0.0.1.evil.example": 403, "evil.example:127": 403, "192.168.0.1:8080": 403,
		"0.0.0.0:8080": 403, "[2001:db8::1]:80": 403,
	} {
		for _, headers := range [][]string{nil, {"Origin", "http://" + host}} {
			code, body := send(open, host, headers...)
			if code != want || (code == 200) != strings.Contains(body, `"ok"`) {
				t.Errorf("Host %s, %v: %d %s, want %d", host, headers, code, body, want)
			}
		}
	}

	// Authentication or an allowlist stops the attack by itself, and lets a
	// local reverse proxy pass the public name on.
	const public = "mcp.example"
	for name, tc := range map[string]struct {
		configure func(*Server)
		headers   []string
	}{
		"token":     {func(s *Server) { s.SetAuthToken("x") }, []string{"Authorization", "Bearer x"}},
		"auth func": {func(s *Server) { s.SetAuthFunc(func(r *http.Request) bool { return r.Header.Get("K") == "x" }) }, []string{"K", "x"}},
		"origins":   {func(s *Server) { s.SetAllowedOrigins([]string{"https://mcp.example"}) }, []string{"Origin", "https://mcp.example"}},
	} {
		url := serve(tc.configure)
		if code, body := send(url, public, tc.headers...); code != 200 {
			t.Errorf("%s: %d %s", name, code, body)
		}
		if code, _ := send(url, "evil.example", "Origin", "http://evil.example"); code == 200 {
			t.Errorf("%s: rebinding got through", name)
		}
	}

	// A proxy may hide the foreign Host, and an auth func may trust whatever
	// comes from this machine. The Origin still gives a page away.
	lax := func(s *Server) { s.SetAuthFunc(func(*http.Request) bool { return true }) }
	for name, url := range map[string]string{
		"open": open, "auth func": serve(lax),
		"auth func over token": serve(func(s *Server) { lax(s); s.SetAuthToken("x") }), // the func wins
	} {
		for origin, want := range map[string]int{
			"http://evil.example": 403, "http://evil.example:8080": 403, "HTTP://evil.example": 403, "null": 403,
			"http://localhost.evil.example": 403, "http://192.168.0.1": 403, "http://": 403,
			"http://localhost@evil.example": 403, "evil.example": 403, "http:evil.example": 403, "garbage": 403,
			"http://localhost:6274": 200, "http://127.0.0.1:1": 200, "http://[::1]:1": 200,
			"https://mcp.example": 200, "chrome-extension://abc": 200,
		} {
			if code, body := send(url, "localhost", "Origin", origin); code != want {
				t.Errorf("%s, Origin %s: %d %s, want %d", name, origin, code, body, want)
			}
		}
	}
	ui := serve(func(s *Server) { lax(s); s.SetAllowedOrigins([]string{"http://ui.example"}) })
	if code, body := send(ui, "localhost", "Origin", "http://ui.example"); code != 200 {
		t.Errorf("allowlisted http origin: %d %s", code, body)
	}
	token := serve(func(s *Server) { s.SetAuthToken("x") })
	if code, body := send(token, "localhost", "Origin", "http://ui.example", "Authorization", "Bearer x"); code != 200 {
		t.Errorf("http origin with a token: %d %s", code, body)
	}

	// Every Origin header counts, whichever comes first.
	for name, h := range map[string]http.Handler{
		"open": NewServer("a", "1").Handler(),
		"origins": func() http.Handler {
			s := NewServer("a", "1")
			s.SetAllowedOrigins([]string{"https://ok"})
			return s.Handler()
		}(),
	} {
		for evil, want := range map[string]int{"": 200, "http://evil.example": 403} {
			if w := post(t, h, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Origin", "https://ok", "Origin", evil); w.Code != want {
				t.Errorf("%s, second Origin %q: %d", name, evil, w.Code)
			}
		}
	}

	// The metadata document stays public.
	r, _ := http.NewRequest(http.MethodGet, serve(func(s *Server) {
		s.SetProtectedResourceMetadata(map[string]any{"resource": "r"})
	})+"/.well-known/oauth-protected-resource", nil)
	r.Host = public
	if resp, err := http.DefaultClient.Do(r); err != nil || resp.StatusCode != 200 {
		t.Errorf("metadata: %v, %v", resp, err)
	} else {
		resp.Body.Close()
	}

	// Elsewhere the public name may be the right one, so only Origin counts.
	r = httptest.NewRequest(http.MethodPost, "http://mcp.example/", nil)
	r.Header.Set("Origin", "http://mcp.example")
	for addr, want := range map[net.Addr]bool{
		&net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 80}: false,
		&net.UnixAddr{Name: "/run/mcp.sock", Net: "unix"}: false,
		&net.TCPAddr{IP: net.IPv6loopback, Port: 80}:      true,
		&net.TCPAddr{IP: net.ParseIP("::ffff:127.0.0.1")}: true,
	} {
		r := r.WithContext(context.WithValue(t.Context(), http.LocalAddrContextKey, addr))
		if host, origin := foreignHostOnLoopback(r), rebindableOrigin(r); host != want || !origin {
			t.Errorf("%v: %v, %v", addr, host, origin)
		}
	}
}

// The table in README.md, "What happens with neither".
func TestDocumentedAccessTable(t *testing.T) {
	origins := []string{"", "http://localhost:3000", "https://app.example.com", "http://app.example.com", "null"}
	token := func(s *Server) { s.SetAuthToken("x") }
	list := func(s *Server) { s.SetAllowedOrigins([]string{"https://app.example.com"}) }
	accept := func(s *Server) { s.SetAuthFunc(func(*http.Request) bool { return true }) }
	for _, row := range []struct {
		name  string
		setup []func(*Server)
		authz string
		want  [5]int
	}{
		{"nothing", nil, "", [5]int{200, 200, 200, 403, 403}},
		{"allowlist", []func(*Server){list}, "", [5]int{200, 403, 200, 403, 403}},
		{"token", []func(*Server){token}, "Bearer x", [5]int{200, 200, 200, 200, 200}},
		{"token missing", []func(*Server){token}, "", [5]int{401, 401, 401, 401, 401}},
		{"token wrong", []func(*Server){token}, "Bearer y", [5]int{401, 401, 401, 401, 401}},
		{"token and allowlist", []func(*Server){token, list}, "Bearer x", [5]int{200, 403, 200, 403, 403}},
		{"auth func", []func(*Server){accept}, "", [5]int{200, 200, 200, 403, 403}},
	} {
		srv := NewServer("a", "1")
		for _, f := range row.setup {
			f(srv)
		}
		ts := httptest.NewServer(srv.Handler())
		for i, origin := range origins {
			r, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			r.Header.Set("Content-Type", "application/json")
			for k, v := range map[string]string{"Origin": origin, "Authorization": row.authz} {
				if v != "" {
					r.Header.Set(k, v)
				}
			}
			resp, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != row.want[i] {
				t.Errorf("%s, Origin %q: %d, want %d", row.name, origin, resp.StatusCode, row.want[i])
			}
		}
		// Preflights get no CORS headers, whatever is set.
		r, _ := http.NewRequest(http.MethodOptions, ts.URL, nil)
		r.Header.Set("Origin", "https://app.example.com")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if c := resp.StatusCode; c != 405 && c != 401 || resp.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s: preflight got %d %v", row.name, c, resp.Header)
		}
		ts.Close()
	}
}

// --- HTTP client ---

func TestClientSpeaksModernOverHTTP(t *testing.T) {
	srv := NewServer("modern", "3")
	srv.SetInstructions("hello")
	srv.ListPageSize = 1
	srv.AddTool(okTool("a", nil))
	srv.AddTool(okTool("né", InputSchema{Properties: map[string]Property{"n": {Type: "integer", Header: "N"}, "s": {Type: "string", Header: "S"}}}))
	srv.AddTool(okTool("z-misannotated", map[string]any{"type": "object", "x-mcp-header": "X"}))
	var methods, versions []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Header.Get("Mcp-Method"))
		versions = append(versions, r.Header.Get("MCP-Protocol-Version"))
		srv.Handler().ServeHTTP(w, r)
	}))
	defer ts.Close()

	c := NewHTTPClient(ts.URL)
	res, err := c.Initialize(t.Context(), "t", "0")
	if err != nil {
		t.Fatal(err)
	}
	if res.ProtocolVersion != ProtocolVersion20260728 || res.ServerInfo != (ServerInfo{"modern", "3"}) || res.Instructions != "hello" {
		t.Fatalf("result = %+v", res)
	}
	if err := c.NotifyInitialized(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The annotated tool is called before it has been listed: the server
	// refuses, and the client learns the annotations and retries.
	if out, err := c.CallTool(t.Context(), "né", map[string]any{"n": 7, "s": "ünï"}); err != nil || out != "ok" {
		t.Fatalf("CallTool = %q, %v", out, err)
	}
	tools, err := c.ListTools(t.Context())
	if err != nil || len(tools) != 2 {
		t.Fatalf("want both pages without the misannotated tool, got %d, %v", len(tools), err)
	}
	var re *RPCError
	if _, err := c.CallTool(t.Context(), "nope", nil); !asRPCError(err, &re) || re.Code != ErrCodeInvalidParams {
		t.Fatalf("unknown tool: %v", err)
	}
	if methods[0] != "server/discover" || strings.Contains(strings.Join(methods, " "), "initialize") {
		t.Errorf("methods = %v", methods)
	}
	for _, v := range versions {
		if v != ProtocolVersion20260728 {
			t.Errorf("versions = %v", versions)
		}
	}
}

func asRPCError(err error, target **RPCError) bool {
	re, ok := err.(*RPCError)
	*target = re
	return ok
}

// A stateful pre-2026 server: rejects server/discover, assigns a session, and
// requires both it and the negotiated version on every later request.
func TestClientFallsBackToLegacySession(t *testing.T) {
	var deleted bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleted = r.Header.Get("Mcp-Session-Id") == "sess"
			return
		}
		var req struct {
			ID     json.RawMessage
			Method string
			Params map[string]any
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "initialize" {
			if req.Params["protocolVersion"] != LatestLegacyProtocolVersion {
				t.Errorf("requested %v", req.Params["protocolVersion"])
			}
			w.Header().Set("Mcp-Session-Id", "sess")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18","serverInfo":{"name":"old","version":"1"}}}`, req.ID)
			return
		}
		if r.Header.Get("Mcp-Session-Id") != "sess" || r.Header.Get("MCP-Protocol-Version") != "2025-06-18" {
			http.Error(w, "no session", http.StatusBadRequest)
			return
		}
		if req.Params["_meta"] != nil {
			t.Errorf("legacy %s carries _meta", req.Method)
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[]}}`, req.ID)
	}))
	defer ts.Close()

	c := NewHTTPClient(ts.URL)
	res, err := c.Initialize(t.Context(), "t", "0")
	if err != nil || res.ProtocolVersion != "2025-06-18" {
		t.Fatalf("%+v, %v", res, err)
	}
	if err := c.NotifyInitialized(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListTools(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil || !deleted {
		t.Fatalf("Close: %v, session deleted = %v", err, deleted)
	}
}

func TestClientRedirectPolicy(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked = true }))
	defer other.Close()
	inner := NewServer("r", "1").Handler()
	mux := http.NewServeMux()
	mux.Handle("/mcp", inner)
	mux.Handle("/same", http.RedirectHandler("/mcp", http.StatusTemporaryRedirect))
	mux.Handle("/get", http.RedirectHandler("/landing", http.StatusFound))
	mux.HandleFunc("/landing", func(_ http.ResponseWriter, r *http.Request) { t.Errorf("followed the redirect with a %s", r.Method) })
	mux.Handle("/other", http.RedirectHandler(other.URL, http.StatusPermanentRedirect))
	ts := httptest.NewServer(mux)
	defer ts.Close()

	for path, ok := range map[string]bool{"/same": true, "/get": false, "/other": false} {
		_, err := NewHTTPClientWithToken(ts.URL+path, "secret").ListTools(t.Context())
		if (err == nil) != ok {
			t.Errorf("%s: err = %v", path, err)
		}
	}
	if leaked {
		t.Error("request was forwarded to another origin")
	}

	for _, tc := range []struct {
		from, to string
		ok       bool
	}{
		{"http://h/a", "https://h/a", true},
		{"https://h/a", "http://h/a", false},
		{"http://h:8080/", "https://h/", false},
		{"https://h/", "https://h:443/", true},
		{"https://h/", "https://evil.h/", false},
	} {
		from, _ := http.NewRequest(http.MethodPost, tc.from, nil)
		to, _ := http.NewRequest(http.MethodPost, tc.to, nil)
		if err := checkRedirect(to, []*http.Request{from}); (err == nil) != tc.ok {
			t.Errorf("%s -> %s: %v", tc.from, tc.to, err)
		}
	}
}

// canned answers every request with result, echoing the id unless id is set.
func canned(t *testing.T, id, result string) *HTTPClient {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ ID json.RawMessage }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if id != "" {
			req.ID = json.RawMessage(id)
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	t.Cleanup(ts.Close)
	return NewHTTPClient(ts.URL)
}

func TestClientRejectsMisbehavingServer(t *testing.T) {
	for name, tc := range map[string]struct{ id, result, want string }{
		"foreign id":      {"99", `{"tools":[]}`, "does not match"},
		"cursor loop":     {"", `{"tools":[],"nextCursor":"x"}`, "repeated a pagination cursor"},
		"input required":  {"", `{"resultType":"input_required"}`, "unsupported result type"},
		"tools not array": {"", `{"tools":{}}`, "decode result"},
	} {
		if _, err := canned(t, tc.id, tc.result).ListTools(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := readCapped(strings.NewReader("12345"), 4); err == nil {
		t.Error("oversized response must fail, not be truncated")
	}
}

// An SSE stream the server leaves open must not hang the call.
func TestClientReturnsBeforeSSEStreamCloses(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"tools\":[]}}\n\n")
		w.(http.Flusher).Flush()
		<-release
	}))
	defer ts.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := NewHTTPClient(ts.URL).ListTools(ctx); err != nil {
		t.Fatal(err)
	}
}

// --- hostile servers ---

// rpcFunc is an rpcCaller answering every call with fn's result.
type rpcFunc func(msg outbound) string

func (f rpcFunc) call(_ context.Context, msg outbound, out any) error {
	return json.Unmarshal([]byte(f(msg)), out)
}
func (f rpcFunc) notify(context.Context, outbound) error { return nil }

func TestListAllLimits(t *testing.T) {
	list := func(f rpcFunc) ([]Tool, error) {
		return listAll[Tool](t.Context(), &clientCore{c: f}, "tools/list", "tools")
	}
	page := 0
	padding := strings.Repeat("x", int(MaxResponseBytes/2))
	if _, err := list(func(outbound) string { // counted wherever it is
		page++
		return fmt.Sprintf(`{"tools":[],"junk":"%s","nextCursor":"%d"}`, padding, page)
	}); err == nil || page > 3 {
		t.Errorf("total size: err = %v after %d pages", err, page)
	}
	if _, err := list(func(outbound) string { return `{"tools":[],"nextCursor":"same"}` }); err == nil {
		t.Error("a repeated cursor must end the listing")
	}
	// Off-spec, but harmless: the cursor goes back exactly as it came.
	tools, err := list(func(msg outbound) string {
		if raw, _ := msg.params["cursor"].(json.RawMessage); string(raw) == "7" {
			return `{"tools":[{"name":"b"}],"nextCursor":null}`
		}
		return `{"tools":[{"name":"a"}],"nextCursor":7}`
	})
	if err != nil || len(tools) != 2 {
		t.Errorf("numeric cursor: %v, %v", tools, err)
	}
}

func TestParamHeaderLimits(t *testing.T) {
	leaf := `{"type":"string","x-mcp-header":"A"}`
	deep := strings.Repeat(`{"properties":{"p":`, 4000) + leaf + strings.Repeat(`}}`, 4000)
	var wide strings.Builder
	for i := 0; i < 100_000; i++ {
		fmt.Fprintf(&wide, `,"p%d":{"type":"string","x-mcp-header":"H%d"}`, i, i)
	}
	for name, schema := range map[string]string{
		"deep": deep,
		"wide": `{"properties":{` + wide.String()[1:] + `}}`,
	} {
		got, err := paramHeadersFromSchema(json.RawMessage(schema))
		if err == nil || len(got) > maxParamHeaders {
			t.Errorf("%s: %d bindings, %v", name, len(got), err)
		}
	}
	// Depth alone is fine in a schema without annotations.
	if _, err := paramHeadersFromSchema(json.RawMessage(strings.Replace(deep, schemaHeaderKey, "x-other", 1))); err != nil {
		t.Error(err)
	}
}

// The byte limit does not bound memory by itself, wherever the values sit.
func TestJSONValueLimit(t *testing.T) {
	many := strings.Repeat("{},", maxJSONValues) + "{}"
	for name, body := range map[string]string{
		"items":  `{"prompts":[` + many + `]}`,
		"nested": `{"prompts":[{"name":"p","arguments":[` + many + `]}]}`,
		"junk":   `{"prompts":[],"x":[` + many + `]}`,
	} {
		cc := &clientCore{c: rpcFunc(func(outbound) string { return body })}
		if _, err := cc.ListPrompts(t.Context()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	cc := &clientCore{c: rpcFunc(func(outbound) string {
		return `{"content":[` + many + `],"contents":[` + many + `],"messages":[{"role":"user","content":[` + many + `]}]}`
	})}
	if _, err := cc.CallTool(t.Context(), "t", nil); err == nil {
		t.Error("CallTool: accepted")
	}
	if _, err := cc.ReadResource(t.Context(), "u"); err == nil {
		t.Error("ReadResource: accepted")
	}
	if _, err := cc.GetPrompt(t.Context(), "p", nil); err == nil {
		t.Error("GetPrompt: accepted")
	}
	// Punctuation inside strings is not structure.
	budget, out := 3, []string{}
	if err := decodeBounded(json.RawMessage(`["{[,\\\"{[,","\\\\"]`), &budget, &out); err != nil || budget != 1 {
		t.Errorf("budget left = %d, %v", budget, err)
	}
}

// A proxy's error page keeps its status even if it looks a bit like ours.
func TestHTTPErrorKeepsStatus(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":{"message":"upstream down","type":"x"}}`)
	}))
	defer ts.Close()
	_, err := NewHTTPClient(ts.URL).ListTools(t.Context())
	if err == nil || !strings.HasPrefix(err.Error(), "http 503") {
		t.Errorf("err = %v", err)
	}
}

// One hiccup must not make a 2026-07-28 server look like a legacy one.
func TestInitializeRetriesDiscover(t *testing.T) {
	h := NewServer("m", "1").Handler()
	for failures, ok := range map[int]bool{1: true, 9: false} {
		seen := 0
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Mcp-Method") == "" { // a modern-only server
				var req struct{ ID json.RawMessage }
				_ = json.NewDecoder(r.Body).Decode(&req)
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"Method not found"}}`, req.ID)
				return
			}
			if seen++; seen <= failures {
				http.Error(w, "warming up", http.StatusServiceUnavailable)
				return
			}
			h.ServeHTTP(w, r)
		}))
		res, err := NewHTTPClient(ts.URL).Initialize(t.Context(), "c", "1")
		if ok && (err != nil || res.ProtocolVersion != ProtocolVersion20260728) || !ok && (err == nil || !strings.Contains(err.Error(), "warming up")) {
			t.Errorf("%d failures: %+v, %v", failures, res, err)
		}
		ts.Close()
	}
}

// An argument that cannot be mirrored into its header is named, not turned
// into a header mismatch from the server.
func TestClientNamesUnsendableArgument(t *testing.T) {
	srv := NewServer("n", "1")
	srv.AddTool(okTool("t", InputSchema{Properties: map[string]Property{"n": {Type: "integer", Header: "N"}}}))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	c := NewHTTPClient(ts.URL)
	if _, err := c.Initialize(t.Context(), "c", "1"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []any{1.5, int64(1) << 60, []int{1}} {
		if _, err := c.CallTool(t.Context(), "t", map[string]any{"n": bad}); err == nil || !strings.Contains(err.Error(), `argument "n"`) {
			t.Errorf("%v: %v", bad, err)
		}
	}
}

// Bindings learned before the tool changed must not block it for good.
func TestClientRefreshesStaleBindings(t *testing.T) {
	srv := NewServer("s", "1")
	srv.AddTool(okTool("t", InputSchema{Properties: map[string]Property{"n": {Type: "integer", Header: "N"}}}))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	c := NewHTTPClient(ts.URL)
	if _, err := c.Initialize(t.Context(), "c", "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListTools(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv.AddTool(okTool("t", InputSchema{Properties: map[string]Property{"n": {Type: "number"}}}))
	if out, err := c.CallTool(t.Context(), "t", map[string]any{"n": 1.5}); err != nil || out != "ok" {
		t.Errorf("CallTool = %q, %v", out, err)
	}
}

// An application that mounts Handler keeps its own server's write timeout.
func TestWriteDeadlineOnlyOnOwnServer(t *testing.T) {
	srv := NewServer("w", "1")
	srv.AddTool(Tool{Name: "big", Handler: func(context.Context, map[string]any) (string, error) { return strings.Repeat("x", 1<<20), nil }})
	own := srv.newHTTPServer()
	for name, tc := range map[string]struct {
		ctx  context.Context
		want bool
	}{"mounted": {t.Context(), false}, "own": {own.BaseContext(nil), true}} {
		w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"big"}}`)).WithContext(tc.ctx)
		r.Header.Set("Content-Type", "application/json")
		own.Handler.ServeHTTP(w, r)
		// 1 MiB earns 128 seconds on top of the base.
		if left := time.Until(w.deadline); tc.want != (left > defaultWriteTimeout+20*time.Second) || !tc.want && !w.deadline.IsZero() {
			t.Errorf("%s: deadline in %v", name, left)
		}
		w = &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		own.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(tc.ctx))
		if w.Code != http.StatusMethodNotAllowed || w.deadline.IsZero() == tc.want {
			t.Errorf("%s: %d with deadline %v", name, w.Code, w.deadline)
		}
	}
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error { d.deadline = t; return nil }

func TestListAllPageLimit(t *testing.T) {
	page := 0
	cc := &clientCore{c: rpcFunc(func(outbound) string { page++; return fmt.Sprintf(`{"nextCursor":"%d"}`, page) })}
	if _, err := listAll[Tool](t.Context(), cc, "tools/list", "tools"); err == nil || page != maxListPages {
		t.Errorf("%v after %d pages", err, page)
	}
}

// A 401 is an answer, not a sign of a legacy server.
func TestInitializeDoesNotFallBackAfter401(t *testing.T) {
	srv := NewServer("u", "1")
	srv.SetAuthToken("k")
	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		srv.Handler().ServeHTTP(w, r)
	}))
	defer ts.Close()
	if _, err := NewHTTPClient(ts.URL).Initialize(t.Context(), "c", "1"); !errors.Is(err, ErrUnauthorized) || requests != 1 {
		t.Errorf("%v after %d requests", err, requests)
	}
}

func TestIsResponseTo(t *testing.T) {
	for body, want := range map[string]bool{
		`{"id":1,"result":{}}`:    true,
		`{"id":1.0,"result":{}}`:  true,
		`{"id":"1","result":{}}`:  true,
		`{"id":null,"error":{}}`:  true,
		`{"id":null,"result":{}}`: false,
		`{"id":2,"result":{}}`:    false,
		`{"id":1.5,"result":{}}`:  false,
		`{"id":"x","result":{}}`:  false,
		`{"id":1,"method":"m"}`:   false,
	} {
		if got := isResponseTo([]byte(body), 1); got != want {
			t.Errorf("%s: %v", body, got)
		}
	}
	if _, err := readSSEResponse(strings.NewReader("\ufeffdata: {\"id\":1,\"result\":{}}\n\n"), 1); err != nil {
		t.Errorf("leading BOM: %v", err)
	}
}
