package gomcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// These targets state the wire contract as invariants. Plain "go test" runs
// their seeds and the corpus in testdata/fuzz; to search for new failures:
//
//	go test ./gomcp -run '^$' -fuzz '^FuzzServerContract$' -fuzztime 60s

// contractServer has one of everything. ran receives each tool call that
// reaches a handler.
func contractServer(ran *[]map[string]any) *Server {
	srv := NewServer("fuzz", "1")
	srv.ListPageSize = 1
	record := func(_ context.Context, args map[string]any) (string, error) {
		*ran = append(*ran, args)
		return `{"ok":true}`, nil
	}
	srv.AddTool(Tool{Name: "t", OutputSchema: map[string]any{"type": "object"}, Handler: record, InputSchema: InputSchema{
		Properties: map[string]Property{
			"s": {Type: "string", Header: "S"}, "i": {Type: "integer", Header: "I"}, "b": {Type: "boolean", Header: "B"},
			"n": {Type: "number"}, "a": {Type: "array"}, "o": {Type: "object"},
		},
		Required: []string{"s"},
	}})
	srv.AddTool(Tool{Name: "né", Handler: record})
	srv.AddResource(Resource{URI: "x://r", Name: "r", Handler: func(context.Context) (string, error) { return "res", nil }})
	srv.AddPrompt(Prompt{Name: "p", Arguments: []PromptArg{{Name: "a", Required: true}}, Handler: func(_ context.Context, args map[string]any) ([]PromptMessage, error) {
		return []PromptMessage{{Role: "user", Content: args["a"].(string)}}, nil
	}})
	return srv
}

// checkResponse verifies that b is one well-formed JSON-RPC response.
func checkResponse(t *testing.T, b []byte) map[string]json.RawMessage {
	t.Helper()
	var resp map[string]json.RawMessage
	if err := json.Unmarshal(b, &resp); err != nil {
		t.Fatalf("response is not a JSON object: %v: %q", err, b)
	}
	if !utf8.Valid(b) {
		t.Fatalf("response is not UTF-8: %q", b)
	}
	_, hasID := resp["id"]
	_, hasResult := resp["result"]
	_, hasError := resp["error"]
	if string(resp["jsonrpc"]) != `"2.0"` || !hasID || hasResult == hasError || resp["method"] != nil {
		t.Fatalf("not a JSON-RPC response: %s", b)
	}
	if hasError {
		var e RPCError
		if err := json.Unmarshal(resp["error"], &e); err != nil || e.Code == 0 || e.Message == "" {
			t.Fatalf("bad error object: %s", b)
		}
		if e.Code == ErrCodeInternal || strings.Contains(e.Message, "panicked") {
			t.Fatalf("server fault: %s", b)
		}
	}
	return resp
}

// checkArgs verifies that a call to "t" satisfied its schema.
func checkArgs(t *testing.T, args map[string]any) {
	t.Helper()
	if _, ok := args["s"].(string); !ok {
		t.Fatalf("handler ran without its required string: %v", args)
	}
	for k, v := range args {
		ok := true
		switch k {
		case "i":
			f, isNum := v.(float64)
			ok = isNum && f == math.Trunc(f)
		case "n":
			_, ok = v.(float64)
		case "b":
			_, ok = v.(bool)
		case "a":
			_, ok = v.([]any)
		case "o":
			_, ok = v.(map[string]any)
		}
		if !ok {
			t.Fatalf("handler saw %s = %v (%T)", k, v, v)
		}
	}
}

var messageSeeds = []string{
	testPing,
	`{"jsonrpc":"2.0","id":"é","method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
	`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
	`{"jsonrpc":"2.0","id":1e2,"method":"tools/list","params":{"cursor":"1"}}`,
	`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":{"s":"x","i":1,"n":1.5,"b":true,"a":[1],"o":{"k":null}}}}`,
	`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":{"s":"x","i":null}}}`,
	`{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"p","arguments":{"a":"x"}}}`,
	`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"x://r"}}`,
	`{"jsonrpc":"2.0","id":1,"result":{}}`,
	`[` + testPing + `]`,
	"{\"jsonrpc\":\"2.0\",\"id\":\"\xff\",\"method\":\"\xff\"}",
	`{"jsonrpc":"2.0","id":1,"id":2,"method":"ping","method":"nope","params":[]}`,
	modernReq("server/discover", ""),
	modernReq("tools/list", `"cursor":"1"`),
	modernReq("tools/call", `"name":"t","arguments":{"s":"x","i":3}`),
	modernReq("resources/read", `"uri":"x://r"`),
	modernReq("ping", ""),
}

// Whatever a stdio client sends, every line gets at most one valid response
// and the server is still there afterwards.
func FuzzServerContract(f *testing.F) {
	for _, s := range messageSeeds {
		f.Add([]byte(s))
	}
	f.Add([]byte(messageSeeds[0] + "\n\n{\n" + messageSeeds[1]))
	const sentinel = `{"jsonrpc":"2.0","id":"sentinel","method":"ping"}`
	f.Fuzz(func(t *testing.T, in []byte) {
		var ran []map[string]any
		srv := contractServer(&ran)
		var out bytes.Buffer
		if err := srv.RunWithIO(io.MultiReader(bytes.NewReader(in), strings.NewReader("\n"+sentinel+"\n")), &out); err != nil {
			t.Fatalf("loop died: %v", err)
		}
		lines := bytes.Split(bytes.TrimSuffix(out.Bytes(), []byte("\n")), []byte("\n"))
		if len(lines) > bytes.Count(in, []byte("\n"))+2 {
			t.Fatalf("%d responses to %q", len(lines), in)
		}
		for _, l := range lines {
			checkResponse(t, l)
		}
		if got := string(lines[len(lines)-1]); got != `{"jsonrpc":"2.0","id":"sentinel","result":{}}` {
			t.Fatalf("server stopped answering: %s", got)
		}
	})
}

// If a POST reaches a tool, then every MCP header on it told the truth about
// the call, and a 2026-07-28 call carried them all.
func FuzzHTTPContract(f *testing.F) {
	const v26 = ProtocolVersion20260728
	for _, s := range messageSeeds {
		f.Add([]byte(s), "", "", "", "", "")
		f.Add([]byte(s), v26, "tools/call", "t", "x", "3")
		f.Add([]byte(s), "2025-11-25", "tools/list", "safe", "=?base64?eA==?=", "3.0")
	}
	f.Fuzz(func(t *testing.T, body []byte, ver, method, name, s, i string) {
		var ran []map[string]any
		h := contractServer(&ran).Handler()
		headers := map[string]string{"Mcp-Protocol-Version": ver, "Mcp-Method": method, "Mcp-Name": name, "Mcp-Param-S": s, "Mcp-Param-I": i}
		r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			if v != "" {
				r.Header.Set(k, v)
			}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)

		switch w.Code {
		case http.StatusOK, http.StatusBadRequest, http.StatusNotFound:
			resp := checkResponse(t, w.Body.Bytes())
			if (w.Code != http.StatusOK) && resp["error"] == nil {
				t.Fatalf("%d with a result: %s", w.Code, w.Body)
			}
		case http.StatusAccepted:
			if w.Body.Len() > 0 || len(ran) > 0 {
				t.Fatalf("202 with body %q, %d calls run", w.Body, len(ran))
			}
		default:
			t.Fatalf("status %d for %q", w.Code, body)
		}

		if len(ran) == 0 {
			return
		}
		if len(ran) > 1 {
			t.Fatalf("one POST ran %d calls", len(ran))
		}
		// Decode the body independently of the server's own parser.
		var msg struct{ method, name, version string }
		var top, params, meta map[string]any
		if err := json.Unmarshal(body, &top); err != nil {
			t.Fatalf("ran a call from an invalid body %q", body)
		}
		params, _ = top["params"].(map[string]any)
		meta, _ = params["_meta"].(map[string]any)
		msg.method, _ = top["method"].(string)
		msg.name, _ = params["name"].(string)
		msg.version, _ = meta[metaKeyProtocolVersion].(string)
		if msg.method != "tools/call" {
			t.Fatalf("method %q ran a tool", msg.method)
		}
		modern := msg.version == v26
		agree := func(header, got, want string) {
			if got == "" && !modern {
				return
			}
			if dec, ok := decodeHeaderValue(got); !ok || dec != want {
				t.Fatalf("ran %q although %s is %q", body, header, got)
			}
		}
		if ver != "" && msg.version != "" && ver != msg.version || ver == v26 && !modern || modern && ver == "" {
			t.Fatalf("ran version %q under header %q", msg.version, ver)
		}
		agree("Mcp-Method", method, "tools/call")
		if method != "" && method != "tools/call" {
			t.Fatalf("Mcp-Method %q", method)
		}
		agree("Mcp-Name", name, msg.name)
		if msg.name != "t" {
			return
		}
		checkArgs(t, ran[0])
		// An empty string argument and an absent header look alike here.
		if want := ran[0]["s"].(string); want != "" {
			agree("Mcp-Param-S", s, want)
		}
		if n, ok := ran[0]["i"].(float64); ok {
			var got float64
			if _, err := fmt.Sscan(i, &got); i != "" && (err != nil || got != n) || i == "" && modern {
				t.Fatalf("ran i=%v although Mcp-Param-I is %q", n, i)
			}
		} else if i != "" {
			t.Fatalf("ran without i although Mcp-Param-I is %q", i)
		}
	})
}

// With a token set, nothing but that token gets past the door.
func FuzzHTTPAuth(f *testing.F) {
	for _, s := range []string{"", "Bearer secret", "bearer secret", "Bearer  secret", "Basic secret", "Bearer secret ", "Bearer\tsecret", "secret"} {
		f.Add(s, "https://ok.example")
		f.Add(s, "null")
	}
	f.Fuzz(func(t *testing.T, authz, origin string) {
		var ran []map[string]any
		srv := contractServer(&ran)
		srv.SetAuthToken("secret")
		srv.SetAllowedOrigins([]string{"https://ok.example"})
		w := post(t, srv.Handler(), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"né"}}`, "Authorization", authz, "Origin", origin)
		allowed := len(authz) == 13 && strings.EqualFold(authz[:7], "bearer ") && authz[7:] == "secret" &&
			(origin == "" || origin == "https://ok.example")
		if allowed != (len(ran) == 1) || allowed != (w.Code == 200) {
			t.Fatalf("authorization %q, origin %q: %d, %d calls", authz, origin, w.Code, len(ran))
		}
	})
}

// roundTrip serves client requests in-process.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Our client and server agree: any call the client can express arrives intact.
func FuzzClientServerRoundTrip(f *testing.F) {
	f.Add("x", int64(1), true, "k", "v")
	f.Add("", int64(-1), false, "", "")
	f.Add(" =?base64?eA==?= ", int64(1<<53-1), true, "\x00", "\r\nX: 1")
	f.Fuzz(func(t *testing.T, s string, i int64, b bool, key, val string) {
		if !utf8.ValidString(s) || !utf8.ValidString(key) || !utf8.ValidString(val) || i > maxSafeInteger || i < -maxSafeInteger {
			t.Skip() // not expressible in JSON, or not exactly
		}
		var ran []map[string]any
		h := contractServer(&ran).Handler()
		c := NewHTTPClient("http://fuzz.invalid/")
		c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			for k, vs := range r.Header {
				for _, v := range vs {
					if strings.ContainsAny(v, "\r\n\x00") || strings.TrimSpace(v) != v {
						t.Fatalf("unsafe header %s: %q", k, v)
					}
				}
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w.Result(), nil
		})
		if _, err := c.Initialize(t.Context(), s, val); err != nil {
			t.Fatal(err)
		}
		out, err := c.CallTool(t.Context(), "t", map[string]any{"s": s, "i": i, "b": b, "o": map[string]any{key: val}})
		if err != nil || out != `{"ok":true}` || len(ran) != 1 {
			t.Fatalf("CallTool = %q, %v after %d runs", out, err, len(ran))
		}
		if got := ran[0]; got["s"] != s || got["i"] != float64(i) || got["b"] != b || got["o"].(map[string]any)[key] != val {
			t.Fatalf("arrived as %v", got)
		}
		msgs, err := c.GetPrompt(t.Context(), "p", map[string]any{"a": s})
		if err != nil || contentText(msgs[0]) != s {
			t.Fatalf("GetPrompt = %v, %v", msgs, err)
		}
	})
}

// A hostile HTTP server can fail our calls, but not crash, hang, or flood us.
func FuzzHTTPClientResponse(f *testing.F) {
	for _, s := range []string{
		`{"jsonrpc":"2.0","id":$ID,"result":{"supportedVersions":["2026-07-28"],"tools":[{"name":"t","inputSchema":{"properties":{"a":{"type":"string","x-mcp-header":"A"}}}}],"content":[{"text":"x"}],"contents":[{"text":"y"}],"messages":[{"role":"user","content":1}]}}`,
		`{"jsonrpc":"2.0","id":$ID,"result":{"protocolVersion":"2025-06-18","tools":null,"nextCursor":"$ID"}}`,
		`{"jsonrpc":"2.0","id":null,"error":{"code":-32020,"message":"m"}}`,
		`{"jsonrpc":"2.0","id":$ID,"error":{}}`, `null`, ``, `[]`,
	} {
		f.Add([]byte(s), "application/json", uint16(200), "")
		f.Add([]byte("event: x\r\ndata: {}\r\n\r\ndata: "+s+"\n\n"), "text/event-stream", uint16(200), "")
		f.Add([]byte(s), "", uint16(401), `Bearer resource_metadata="https://a/\"b"`)
	}
	f.Fuzz(func(t *testing.T, body []byte, ctype string, status uint16, challenge string) {
		requests := 0
		c := NewHTTPClient("http://fuzz.invalid/")
		c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if requests++; requests > 4*maxListPages {
				t.Fatal("client does not stop asking")
			}
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			if r.Body != nil {
				_ = json.NewDecoder(r.Body).Decode(&req)
			}
			return &http.Response{
				StatusCode: 200 + int(status)%400, Request: r,
				Header: http.Header{"Content-Type": {ctype}, "Www-Authenticate": {challenge}, "Mcp-Session-Id": {"s"}},
				Body:   io.NopCloser(bytes.NewReader(bytes.ReplaceAll(body, []byte("$ID"), req.ID))),
			}, nil
		})
		ctx := t.Context()
		res, err := c.Initialize(ctx, "c", "1")
		if err == nil && !isSupportedProtocolVersion(res.ProtocolVersion) {
			t.Fatalf("accepted version %q", res.ProtocolVersion)
		}
		if err := c.NotifyInitialized(ctx); err != nil && 200+int(status)%400 == 401 {
			if !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("401 became %v", err)
			}
		}
		_, _ = c.ListTools(ctx)
		_, _ = c.CallTool(ctx, "t", map[string]any{"a": "b"})
		_, _ = c.ListResources(ctx)
		_, _ = c.ReadResource(ctx, "u")
		_, _ = c.GetPrompt(ctx, "p", nil)
		_ = c.Close()
	})
}

// Whatever a stdio server prints, a waiting call ends exactly once.
func FuzzStdioClientReader(f *testing.F) {
	for _, s := range []string{
		`{"id":1,"result":{}}`, `{"id":null,"error":{"code":-32600}}`, `{"id":null,"error":{"code":1}}`, `{"id":1,"method":"ping"}`, "\n\n{\n", `{"id":"1"}` + "\n" + `{"id":1.0}`, `null`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		ch := make(chan stdioReply, 1)
		c := &StdioClient{pending: map[int64]stdioCall{1: {reply: ch}}, readerDone: make(chan struct{})}
		c.readLoop(bytes.NewReader(in))
		if len(ch) != 1 || len(c.pending) != 0 {
			t.Fatalf("%d replies, %d still pending", len(ch), len(c.pending))
		}
		if r := <-ch; r.err == nil {
			_ = decodeRPCResponse(r.body, new(map[string]json.RawMessage))
		}
	})
}

func FuzzParamHeadersFromSchema(f *testing.F) {
	for _, s := range []string{
		`{"properties":{"a":{"type":"string","x-mcp-header":"A"}}}`,
		`{"properties":{"a":{"type":"integer","x-mcp-header":"A"},"b":{"type":"integer","x-mcp-header":"a"}}}`,
		`{"x-mcp-header":1,"items":[{"$defs":{"x-mcp-header":{}}}]}`,
	} {
		f.Add([]byte(s), []byte(`{"a":"b"}`))
	}
	f.Fuzz(func(t *testing.T, schema, args []byte) {
		if !json.Valid(schema) {
			t.Skip()
		}
		bindings, err := paramHeadersFromSchema(json.RawMessage(schema), true)
		if len(bindings) > maxParamHeaders {
			t.Fatalf("%d bindings", len(bindings))
		}
		if err != nil {
			return
		}
		seen := map[string]bool{}
		for _, b := range bindings {
			if key := strings.ToLower(b.name); !isHeaderToken(b.name) || seen[key] || len(b.path) == 0 {
				t.Fatalf("binding %+v", b)
			} else {
				seen[key] = true
			}
		}
		var decoded map[string]any
		if json.Unmarshal(args, &decoded) != nil {
			return
		}
		h := http.Header{}
		sendable := true
		for _, b := range bindings {
			if arg := b.lookup(decoded); arg != nil {
				_, ok := headerString(arg)
				sendable = sendable && ok
			}
		}
		if err := setRequestHeaders(h, "tools/call", map[string]any{"name": "t", "arguments": decoded}, bindings); (err == nil) != sendable {
			t.Fatalf("err = %v for %v", err, decoded)
		} else if err != nil {
			return
		}
		// What the client sends for a value is what the server accepts for it.
		for _, b := range bindings {
			v := h.Get(headerParamPrefix + b.name)
			dec, ok := decodeHeaderValue(v)
			if arg := b.lookup(decoded); !ok || arg != nil && !b.matches(dec, arg) {
				t.Fatalf("%s: sent %q for %v", b.name, v, arg)
			}
		}
	})
}

func FuzzHeaderValue(f *testing.F) {
	for _, s := range []string{"", "a", " a", "é", "a\r\nb", "=?base64?eA==?=", "=?base64?=", "=?BASE64?eA==?=", "\xff"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		enc := encodeHeaderValue(s)
		for i := 0; i < len(enc); i++ {
			if enc[i] < 0x20 || enc[i] > 0x7e {
				t.Fatalf("%q encodes to %q", s, enc)
			}
		}
		if dec, ok := decodeHeaderValue(enc); ok != utf8.ValidString(s) || ok && dec != s {
			t.Fatalf("%q -> %q -> %q, %v", s, enc, dec, ok)
		}
		_, _ = decodeHeaderValue(s)
	})
}

// The 401 challenge delivers the metadata URL it was given.
func FuzzAuthChallenge(f *testing.F) {
	for _, s := range []string{"https://a/b", `a"b\c`, `x, resource_metadata="y"`, `\`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, url string) {
		srv := NewServer("c", "1")
		srv.SetAuthToken("k")
		srv.SetResourceMetadataURL(url)
		w := post(t, srv.Handler(), testPing)
		if got := newAuthError(w.Header(), nil).ResourceMetadata; got != url {
			t.Fatalf("%q arrived as %q", url, got)
		}
		challengeParam(url, "resource_metadata")
	})
}

// SafeJoin never names anything outside root. os.Root is the oracle.
func FuzzSafeJoin(f *testing.F) {
	base, err := filepath.EvalSymlinks(f.TempDir())
	if err != nil {
		f.Fatal(err)
	}
	dir := filepath.Join(base, "root")
	for _, d := range []string{"root/a/b", "outside", "rootevil"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			f.Fatal(err)
		}
	}
	for _, file := range []string{"root/a/file", "outside/secret", "rootevil/secret"} {
		if err := os.WriteFile(filepath.Join(base, file), nil, 0o600); err != nil {
			f.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"in": "a", "out": "../outside", "dangling": "../outside/new", "loop": "loop", "abs": "/", "a/up": "..", "a/b/upup": "../../..", "evil": "../rootevil",
	} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			f.Skip(err)
		}
		f.Add(link)
		f.Add(link + "/secret")
		f.Add(link + "/../a/new")
	}
	for _, s := range []string{"", ".", "..", "a/file", "a/file/x", "a//b/./new/deep", "../rootevil/secret", dir + "/a", dir + "evil/secret", "a/up/a/up/out/secret", "a\x00b"} {
		f.Add(s)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { root.Close() })

	f.Add(strings.Repeat("a/", 1<<16)) // cost must not explode with length
	f.Fuzz(func(t *testing.T, path string) {
		got, err := SafeJoin(dir, path)
		if err != nil {
			return
		}
		rel, err := filepath.Rel(dir, got)
		if err != nil || !filepath.IsLocal(rel) {
			t.Fatalf("%q resolved to %q", path, got)
		}
		// Whatever the OS finds there, os.Root must also find inside root.
		if want, err := os.Stat(got); err == nil {
			if in, err := root.Stat(rel); err != nil || !os.SameFile(in, want) {
				t.Fatalf("%q resolved to %q, which os.Root rejects: %v", path, got, err)
			}
		} else if real, err := filepath.EvalSymlinks(filepath.Dir(got)); err == nil && !strings.HasPrefix(real+"/", dir+"/") {
			t.Fatalf("%q would be created in %q", path, real)
		}
	})
}
