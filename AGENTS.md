# AGENTS.md

> This file is for AI coding agents. Read it before working on this repository.

## Project Identity

**go-mcp** is a zero-dependency [Model Context Protocol](https://modelcontextprotocol.io) server framework for Go. It lets you build MCP-compatible servers that expose tools, resources, and prompts to AI clients (Claude Desktop, Cursor, etc.) — as a single Go binary with zero external dependencies.

## Architecture

```
stdio (os.Stdin/os.Stdout)
    │
    ▼
newline-delimited JSON-RPC 2.0  ← one message per line (MCP stdio framing)
    │
    ▼
Server.run()  ← dispatch loop
    ├── unparseable line              → -32700 / -32600, loop keeps serving
    ├── oversized line                → -32600, remainder discarded
    ├── "initialize"                  → legacy handshake (version negotiated)
    ├── "notifications/initialized"   → consumed silently
    ├── "server/discover"             → 2026-07-28 capability probe
    ├── "ping"                        → empty result (legacy clients)
    ├── "tools/list"                  → registered tools metadata
    ├── "tools/call"                  → dispatch to Tool.Handler
    ├── "resources/list"              → registered resources metadata
    ├── "resources/read"              → dispatch to Resource.Handler
    ├── "resources/templates/list"    → empty catalog (spec-compliant)
    ├── "prompts/list"                → registered prompts metadata
    └── "prompts/get"                 → dispatch to Prompt.Handler
```

## Code Map

| File | Purpose |
|------|---------|
| `gomcp/types.go` | Tool, Resource, Prompt, InputSchema, handler signatures |
| `gomcp/jsonrpc.go` | JSON-RPC 2.0 types, message parsing (`parseMessage`), `_meta` envelope check |
| `gomcp/protocol.go` | Protocol versions, error codes, negotiation, pagination |
| `gomcp/headers.go` | MCP HTTP headers: encoding, `x-mcp-header` bindings, header/body cross-check (both sides) |
| `gomcp/path.go` | `SafeJoin` — path-traversal-safe filesystem helper |
| `gomcp/server.go` | Server struct, Run(), all JSON-RPC method handlers |
| `gomcp/httpserver.go` | MCP Streamable HTTP transport (`Handler`, `ListenAndServe`, `Serve`); pluggable auth and the public well-known endpoint |
| `gomcp/client.go` | MCP client (`Client` interface, `NewHTTPClient`, `NewStdioClient`); `SetAuthProvider`, typed `AuthError` |
| `gomcp/hardening_test.go`, `gomcp/stdio_client_hardening_test.go` | Regression tests for wire conformance and security fixes |
| `gomcp/fuzz_test.go` | Fuzz targets stating the wire contract as invariants; commit any failing input it writes to `testdata/fuzz` |
| `gomcp/server_test.go` | Unit + integration tests (pipe-based) |
| `gomcp/protocol_test.go` | 2026-07-28 + security tests |
| `gomcp/httpserver_test.go`, `gomcp/client_test.go`, `gomcp/http_e2e_test.go` | HTTP transport, client, and loopback E2E tests |
| `gomcp/e2e_test.go` | Subprocess E2E test |
| `examples/greet/main.go` | Canonical example MCP server |

## Conventions

- **Zero dependencies.** Only Go stdlib — `encoding/json`, `bufio`, `context`, `fmt`, `io`, `os`. Never add a third-party import to go.mod.
- **The module path ends in `/v2`.** Import `github.com/BackendStack21/go-mcp/v2/gomcp`; the path without `/v2` is the v1 line.
- **Interfaces over structs.** Handler signatures use `context.Context` + maps for extensibility. Future: typed generics.
- **Tests use pipes.** Integration tests simulate stdio with `io.Pipe()`. E2E tests spawn a real subprocess via `os/exec`.
- **Error codes follow JSON-RPC 2.0.** `-32700` = parse error (broken JSON), `-32600` = invalid request (well-formed JSON that is not a Request object, id `null`), `-32601` = method not found, `-32602` = invalid params (also: unknown tool or missing envelope field for 2026-07-28 requests), `-32603` = internal error (unencodable result), `-32000` = application error, `-32020` = HTTP header/body mismatch, `-32022` = unsupported protocol version.
- **Bad input never kills the loop.** A malformed line is answered in-band and the server keeps serving; `RunWithIO` returns only on EOF or a read/write failure.
- **Inbound messages are size-capped.** One line may carry at most `Server.MaxRequestBytes` bytes (default `DefaultMaxRequestBytes`, 10 MiB; negative disables — not recommended). An oversized line is answered with `-32600` (id null), its remainder discarded, and the loop keeps serving — a single line can never exhaust memory.
- **Go naming.** Exported types are PascalCase. Unexported internals are camelCase. Test functions are `TestXxx`.
- **Protocol versions.** Default is `2026-07-28`. Legacy `initialize` still works and echoes `2024-11-05`, `2025-03-26`, `2025-06-18`, or `2025-11-25` when the client asks for them, and otherwise answers `2025-11-25` (or the version set with `SetProtocolVersion`), never `2026-07-28`. A 2026-07-28 request must carry protocolVersion and clientCapabilities in `_meta`; `initialize` and `ping` do not exist in that era. 2026-only fields (`resultType`, `ttlMs`, `cacheScope`, result `_meta`) are emitted only when the request declares `2026-07-28`.
- **Headers never contradict the body.** Over HTTP a 2026-07-28 request must mirror version, method, name, and `x-mcp-header` arguments into headers; any mismatch is `400` + `-32020`. Older requests need not send these headers, but are rejected the same way if one contradicts the body. Gateways authorize on those headers, so do not relax this.
- **Arguments are checked before handlers run.** Top-level `Required` and primitive types from `InputSchema`; required prompt arguments too.
- **The client trusts no server.** Responses, paginated totals, and schema walks are capped, ids checked, and cross-origin redirects refused. Keep every cost proportional to the bytes received.
- **Handshake order differs by transport.** HTTP clients probe `server/discover` first; stdio clients send `initialize` first, since some legacy servers exit on anything else.
- **Pluggable HTTP auth.** `SetAuthFunc` replaces (wins over) the `SetAuthToken` static check; a rejected request gets `401` with `WWW-Authenticate: Bearer realm="mcp"`, plus `resource_metadata="<url>"` when `SetResourceMetadataURL` is set. `SetProtectedResourceMetadata` serves `GET /.well-known/oauth-protected-resource` publicly (before the origin, host, and auth checks). The library validates no tokens itself.
- **Open servers refuse rebinding pages.** With no auth and no Origin allowlist, a request arriving on a loopback address must name `localhost` or a loopback IP, else `403` (DNS rebinding). On any address, an `Origin` that is `null`, malformed, or a non-local `http://` one is refused as well, also with an auth func, since a proxy may have rewritten `Host`. Never resolve the name: the attacker controls it. When in doubt, refuse.
- **Client auth errors are typed.** A `401` becomes `*gomcp.AuthError` (`ResourceMetadata`, `Body`); use `errors.As`, or `errors.Is(err, gomcp.ErrUnauthorized)`. `HTTPClient.SetAuthProvider`/`WithAuthHeader` supply the Authorization header per request (wins over the static token; empty falls back; nil clears).
- **Handlers must not kill the loop.** A panicking or timed-out handler is answered in-band; registration maps are mutex-protected.

## Testing

```bash
# All tests
go test ./gomcp/ -v

# E2E only (requires Go in PATH)
go test ./gomcp/ -run TestE2E -v

# Fuzz one contract (targets are in fuzz_test.go; seeds run with every go test)
go test ./gomcp/ -run '^$' -fuzz '^FuzzServerContract$' -fuzztime 60s
```

## Building an MCP server with this

```go
srv := gomcp.NewServer("my-server", "1.0.0")

srv.AddTool(gomcp.Tool{
    Name:        "echo",
    Description: "Echo back the message",
    InputSchema: gomcp.InputSchema{
        Type: "object",
        Properties: map[string]gomcp.Property{
            "message": {Type: "string"},
        },
    },
    Handler: func(ctx context.Context, args map[string]any) (string, error) {
        return args["message"].(string), nil
    },
})

srv.Run() // blocks on stdio
```

## Philosophy

- **Simple.** One small package. Readable by humans and agents alike.
- **Fast.** Zero-allocation JSON decoding where possible. Tiny binary.
- **Agent-first.** Built for AI agents that need to expose Go-side tools. The AGENTS.md you're reading now is part of the product.
- **Go-native.** Idiomatic Go, not a TypeScript port. Uses Go's strengths: interfaces, zero-deps compilation, single-binary deploy.
