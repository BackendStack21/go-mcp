package gomcp

import (
	"testing"
	"time"
)

// checkEnvelope reads the version from _meta only, and validates what a
// 2026-07-28 request must carry there.
func TestCheckEnvelope(t *testing.T) {
	const v, caps = `"io.modelcontextprotocol/protocolVersion":`, `"io.modelcontextprotocol/clientCapabilities":`
	cases := []struct {
		name, params, version string
		modern                bool
		code                  int
	}{
		{"modern", `{"_meta":{` + v + `"2026-07-28",` + caps + `{}},"protocolVersion":"2024-11-05"}`, "2026-07-28", true, 0},
		{"top level is not the envelope", `{"protocolVersion":"2025-03-26"}`, "", false, 0},
		{"empty", `{}`, "", false, 0},
		{"null", `null`, "", false, 0},
		{"unrelated meta", `{"_meta":{"progressToken":1}}`, "", false, 0},
		{"legacy version in meta", `{"_meta":{` + v + `"2025-11-25"}}`, "2025-11-25", false, 0},
		{"meta not an object", `{"_meta":[1]}`, "", false, ErrCodeInvalidParams},
		{"version not a string", `{"_meta":{` + v + `5}}`, "", false, ErrCodeInvalidParams},
		{"missing capabilities", `{"_meta":{` + v + `"2026-07-28"}}`, "2026-07-28", false, ErrCodeInvalidParams},
		{"null capabilities", `{"_meta":{` + v + `"2026-07-28",` + caps + `null}}`, "2026-07-28", false, ErrCodeInvalidParams},
		{"unknown version", `{"_meta":{` + v + `"2099-01-01"}}`, "2099-01-01", false, ErrCodeUnsupportedProtocolVersion},
	}
	for _, tc := range cases {
		req, perr := parseMessage([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":` + tc.params + `}`))
		if perr != nil {
			t.Fatalf("%s: %+v", tc.name, perr)
		}
		code := 0
		if e := req.checkEnvelope(); e != nil {
			code = e.Error.Code
		}
		if code != tc.code || req.version != tc.version || req.modern != tc.modern {
			t.Errorf("%s: code=%d version=%q modern=%v", tc.name, code, req.version, req.modern)
		}
	}
}

// negotiateProtocolVersion fallback chain.
func TestNegotiateProtocolVersionFallback(t *testing.T) {
	if got := negotiateProtocolVersion("2025-11-25", "fallback-ver"); got != "2025-11-25" {
		t.Errorf("supported echo = %q", got)
	}
	if got := negotiateProtocolVersion("1999-01-01", "fallback-ver"); got != "fallback-ver" {
		t.Errorf("fallback = %q", got)
	}
	// initialize must never negotiate 2026-07-28, which removed it.
	for _, tc := range [][2]string{{"", ""}, {"", DefaultProtocolVersion}, {ProtocolVersion20260728, DefaultProtocolVersion}} {
		if got := negotiateProtocolVersion(tc[0], tc[1]); got != LatestLegacyProtocolVersion {
			t.Errorf("negotiate(%q, %q) = %q", tc[0], tc[1], got)
		}
	}
}

// handlerContext override semantics.
func TestHandlerContextOverride(t *testing.T) {
	s := &Server{}
	base := time.Second
	ctx, cancel := s.handlerContext(t.Context(), base)
	defer cancel()
	dl, ok := ctx.Deadline()
	if !ok || time.Until(dl) > base {
		t.Fatalf("deadline missing or too far: %v %v", ok, dl)
	}

	// Negative override disables the timeout entirely.
	ctx2, cancel2 := s.handlerContext(t.Context(), -1)
	defer cancel2()
	if _, ok := ctx2.Deadline(); ok {
		t.Fatal("negative override should disable deadline")
	}
}

// decodeRPCResponse: literal null result is present (len 4) and accepted
// with a nil out; it is not treated as missing.
func TestDecodeRPCResponseNullResult(t *testing.T) {
	if err := decodeRPCResponse([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`), nil); err != nil {
		t.Fatalf("null result with nil out should pass, got %v", err)
	}
}
