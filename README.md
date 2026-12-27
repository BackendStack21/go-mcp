# go-mcp

> Zero-dependency Model Context Protocol (MCP) server framework for Go — stdio and Streamable HTTP transports, plus MCP clients for both.

Zero-dependency [Model Context Protocol](https://modelcontextprotocol.io) server framework for Go. Expose your Go code as **tools**, **resources**, and **prompts** that AI agents can call. Stdio and Streamable HTTP transports, plus clients for both. Single binary. No runtime.

```bash
go get github.com/BackendStack21/go-mcp
```

---

## What can you build with this?

An MCP server turns any Go program into an AI-accessible service. The AI client (Claude Desktop, Cursor, Cody) discovers your tools, calls them, and reads your resources — all over stdin/stdout JSON-RPC.

### Your first MCP server — 30 seconds

```go
package main

import (
	"context"
	"fmt"
	"github.com/BackendStack21/go-mcp/gomcp"
)

func main() {
	srv := gomcp.NewServer("greeter", "1.0.0")

	srv.AddTool(gomcp.Tool{
		Name:        "greet",
		Description: "Greet a person by name",
		InputSchema: gomcp.InputSchema{
			Type:       "object",
			Properties: map[string]gomcp.Property{
				"name": {Type: "string", Description: "The name to greet"},
			},
			Required: []string{"name"},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			return fmt.Sprintf("Hello, %s!", args["name"]), nil
		},
	})

	srv.Run() // blocks on stdin
}
```

```json
// ~/.claude/claude_desktop_config.json
{
  "mcpServers": {
    "greeter": { "command": "greeter" }
  }
}
```

---

## Use Cases

### Database Explorer — give AI safe, read-only SQL access

Let an AI agent explore your schema, run queries, and analyze data — without giving it raw database credentials.

```go
srv.AddTool(gomcp.Tool{
	Name:        "db_query",
	Description: "Run a read-only SQL query against the database",
	InputSchema: gomcp.InputSchema{
		Type: "object",
		Properties: map[string]gomcp.Property{
			"query": {Type: "string", Description: "SELECT query to execute"},
		},
		Required: []string{"query"},
	},
	Handler: func(ctx context.Context, args map[string]any) (string, error) {
		query := args["query"].(string)
		if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "SELECT") {
			return "", fmt.Errorf("only SELECT queries allowed")
		}
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		return formatAsTable(rows)
	},
})

srv.AddResource(gomcp.Resource{
	URI:      "db://schema",
	Name:     "Database Schema",
	MimeType: "text/plain",
	Handler: func(ctx context.Context) (string, error) {
		return getDBSchema(), nil
	},
})
```

The AI can now: "How many users signed up this week?" → calls `db_query`. "Show me the table structure" → reads `db://schema`.

### Kubernetes Operations — kubectl as an MCP server

Expose your cluster to AI for diagnostics and operations.

```go
srv.AddTool(gomcp.Tool{
	Name:        "kubectl",
	Description: "Run a kubectl command and return the output",
	InputSchema: gomcp.InputSchema{
		Type: "object",
		Properties: map[string]gomcp.Property{
			"args": {Type: "array", Description: "kubectl arguments (e.g. ['get', 'pods', '-n', 'default'])"},
		},
		Required: []string{"args"},
	},
	Handler: func(ctx context.Context, args map[string]any) (string, error) {
		rawArgs := args["args"].([]any)
		cmdArgs := make([]string, len(rawArgs))
		for i, a := range rawArgs { cmdArgs[i] = a.(string) }
		out, err := exec.CommandContext(ctx, "kubectl", cmdArgs...).Output()
		return string(out), err
	},
})
```

Now: "Why is the payments service failing?" → `kubectl describe deployment payments`, `kubectl logs payments-abc123`.

### System Monitor — expose your server's vitals as resources

```go
srv.AddResource(gomcp.Resource{
	URI:      "system://cpu",
	Name:     "CPU Usage",
	MimeType: "application/json",
	Handler: func(ctx context.Context) (string, error) {
		info := map[string]any{
			"cores":   runtime.NumCPU(),
			"percent": getCPUPercent(),
		}
		data, _ := json.Marshal(info)
		return string(data), nil
	},
})

srv.AddResource(gomcp.Resource{
	URI:      "system://memory",
	Name:     "Memory Usage",
	MimeType: "application/json",
	Handler: func(ctx context.Context) (string, error) {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return fmt.Sprintf(`{"alloc_mb": %d, "total_mb": %d}`, m.Alloc/1e6, m.Sys/1e6), nil
	},
})
```

### API Integration — bridge any REST API to AI

```go
srv.AddTool(gomcp.Tool{
	Name:        "github_user",
	Description: "Get GitHub user profile information",
	InputSchema: gomcp.InputSchema{
		Type: "object",
		Properties: map[string]gomcp.Property{
			"username": {Type: "string", Description: "GitHub username"},
		},
		Required: []string{"username"},
	},
	Handler: func(ctx context.Context, args map[string]any) (string, error) {
		resp, err := http.Get(fmt.Sprintf("https://api.github.com/users/%s", args["username"]))
		if err != nil { return "", err }
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body), nil
	},
})
```

### Filesystem Navigator — give AI safe, scoped file access

```go
srv.AddTool(gomcp.Tool{
	Name:        "read_file",
	Description: "Read a file from the project directory",
	InputSchema: gomcp.InputSchema{
		Type: "object",
		Properties: map[string]gomcp.Property{
			"path": {Type: "string", Description: "Relative path within the project"},
		},
		Required: []string{"path"},
	},
	Handler: func(ctx context.Context, args map[string]any) (string, error) {
		path, _ := args["path"].(string)
		full, err := gomcp.SafeJoin("/var/project", path)
		if err != nil {
			return "", err
		}
		data, err := os.ReadFile(full)
		return string(data), err
	},
})
```

### Multi-tool Server — combine everything

```go
func main() {
	srv := gomcp.NewServer("devops-assistant", "1.0.0")

	// Tools: actions the AI can take
	srv.AddTool(deployTool())
	srv.AddTool(restartServiceTool())
	srv.AddTool(runTestsTool())

	// Resources: data the AI can read
	srv.AddResource(deploymentStatusResource())
	srv.AddResource(errorLogsResource())
	srv.AddResource(metricsResource())

	// Prompts: templates for common tasks
	srv.AddPrompt(incidentResponsePrompt())
	srv.AddPrompt(codeReviewPrompt())

	srv.Run()
}
```

The AI now has a full DevOps toolkit — deploy, debug, monitor, and respond to incidents. All through a single binary.

---

## API Reference

### `gomcp.NewServer(name, version string) *Server`

Creates a new MCP server. `name` and `version` are reported to the client during the `initialize` handshake.

### `srv.AddTool(tool Tool)`

Register a callable tool. The AI sees the `Name`, `Description`, and `InputSchema`. When called, the `Handler` runs.

```go
type Tool struct {
	Name         string           `json:"name"`
	Title        string           `json:"title,omitempty"`
	Description  string           `json:"description,omitempty"`
	InputSchema  any              `json:"inputSchema"` // InputSchema, or any JSON Schema value
	OutputSchema any              `json:"outputSchema,omitempty"`
	Annotations  *ToolAnnotations `json:"annotations,omitempty"`
	Handler      ToolHandler      `json:"-"`
}

type ToolHandler func(ctx context.Context, args map[string]any) (string, error)
```

- **Arguments are checked first.** With a `gomcp.InputSchema`, missing `Required` arguments and values of the wrong primitive type are answered as a tool error (`isError: true`) without running the handler. Only `Required` and top-level types are checked: not nested objects. Any other schema value is advertised as is and left to your handler to enforce.
- **Structured output.** With an `OutputSchema` set, a handler that returns JSON also gets it emitted as `structuredContent` (for clients older than 2026-07-28, only if it is an object).
- **Header mirroring.** `Property{Type: "string", Header: "Region"}` (`x-mcp-header`) makes 2026-07-28 HTTP clients repeat that argument as `Mcp-Param-Region`, so a gateway can route on it. The server rejects requests where the two disagree. A tool with an invalid annotation (a duplicate name, or a type other than string, integer, or boolean) is logged and refused over 2026-07-28 HTTP.

### `srv.AddResource(res Resource)`

Register a readable resource identified by URI. The AI can list available resources and read them on demand.

```go
type Resource struct {
	URI         string          `json:"uri"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	MimeType    string          `json:"mimeType,omitempty"`
	Handler     ResourceHandler `json:"-"`
}

type ResourceHandler func(ctx context.Context) (string, error)
```

### `srv.AddPrompt(prompt Prompt)`

Register a prompt template. The AI requests a prompt by name with arguments, and gets back formatted messages.

```go
type Prompt struct {
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Arguments   []PromptArg   `json:"arguments,omitempty"`
	Handler     PromptHandler `json:"-"`
}

type PromptArg struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

type PromptHandler func(ctx context.Context, args map[string]any) ([]PromptMessage, error)

type PromptMessage struct {
	Role    string `json:"role"`    // "user" or "assistant"
	Content any    `json:"content"` // string (sent as a text block) or content block
}

// Helper:
func NewTextContent(text string) map[string]any
```

A `prompts/get` that omits a `Required` argument gets `-32602`; the handler does not run.

### `srv.Run() error`

Starts the server loop. Reads JSON-RPC 2.0 from `os.Stdin`, writes responses to `os.Stdout`. Blocks until stdin closes (EOF).

### `srv.Handler() http.Handler` / `srv.ListenAndServe(addr) error` / `srv.Serve(l net.Listener) error`

Serves the same JSON-RPC dispatch over the MCP **Streamable HTTP** transport. Each `POST` carries one JSON-RPC message; responses are `application/json` or SSE (when the client's `Accept` prefers it), notifications get `202`, and anything but `POST` (with a JSON body) is `405`/`415`. Reuses `MaxRequestBytes` and `HandlerTimeout`. Stateless — no session management, no server-initiated streams.

A `2026-07-28` request must carry `MCP-Protocol-Version`, `Mcp-Method`, and (for calls and reads) `Mcp-Name` headers that match its body; a mismatch is `400` with JSON-RPC error `-32020`. It also gets `400` when it cannot be parsed or its `_meta` is incomplete, and `404` for an unknown method; every other error, bad params included, is a JSON-RPC error with status `200`. For older clients all errors are, except that an unsupported version or a contradicting header is `400`.

Older clients do not send these headers, so a gateway that authorizes on them must refuse requests that lack them. When any request does carry one, it may not contradict the body.

```go
srv := gomcp.NewServer("my-server", "1.0.0")
// ... register tools ...
srv.ListenAndServe("localhost:8080") // blocks
```

`ListenAndServe` and `Serve` time out slow clients: a response must be read within 60 seconds plus one second per 8 KiB. If you mount `srv.Handler()` on your own `http.Server`, set its `ReadTimeout` and `WriteTimeout`.

### Client — `gomcp.NewHTTPClient(url)` / `gomcp.NewStdioClient(path, args...)`

Both return the same `Client` interface, safe for concurrent use:

```go
c := gomcp.NewHTTPClient("http://localhost:8080")
// or: c, err := gomcp.NewStdioClient("./my-server")
res, _ := c.Initialize(ctx, "my-client", "1.0.0")
c.NotifyInitialized(ctx)
tools, _ := c.ListTools(ctx)
out, _ := c.CallTool(ctx, "echo", map[string]any{"message": "hi"})
```

Methods: `Initialize`, `NotifyInitialized`, `ListTools`, `CallTool`, `ListResources`, `ReadResource`, `ListPrompts`, `GetPrompt`, `Close`.

- `Initialize` works with both generations of server. Over HTTP it probes `server/discover` and falls back to the legacy handshake. Over stdio it does the reverse, because some legacy servers exit if anything precedes `initialize`; a server that speaks both therefore gets the legacy protocol there. `NotifyInitialized` is a no-op when the modern protocol was negotiated.
- List methods follow `nextCursor` and return every page, up to 1000 pages, one million JSON values, and 64 MiB in total.
- A server error is a `*gomcp.RPCError` (`Code`, `Message`, `Data`); use `errors.As`.
- The HTTP client refuses redirects to another origin: tool arguments and credentials go only to the server you named.
- `Close` on a stdio client gives the server two seconds to exit after stdin closes, then kills it.

### `srv.SetAuthToken(token string)` / `srv.SetAllowedOrigins(origins []string)`

Optional HTTP-transport hardening:

- **Bearer auth** — when a token is set, every request must carry `Authorization: Bearer <token>`; anything else gets `401` with a `WWW-Authenticate: Bearer` challenge. Comparison is constant-time (`crypto/subtle`). Pair with any external token issuer (OAuth resource server, API gateway, or a plain static key).
- **Origin allowlist** — when set, browser requests with an `Origin` not on the list get `403` (DNS-rebinding / CSRF defense, per 2025-11-25 spec guidance). Non-browser clients (no `Origin` header) are unaffected.

- **Host check** — with neither authentication nor an allowlist set, a request that arrives on a loopback address gets `403` unless its `Host` is `localhost` or a loopback IP. Otherwise any web page could reach a local server by DNS rebinding. Any other name for the machine is refused too, such as a hosts-file alias, `host.docker.internal`, or the public name forwarded by a local reverse proxy. To use one, set a token or an allowlist.

  A proxy may rewrite `Host` (nginx does by default), so such a request also gets `403` if its `Origin` is `null` or a plain `http://` one that is not local. This applies with `SetAuthFunc` too. If you serve a browser UI over plain `http://` from another name, set a token, or add its origin to the allowlist along with any other browser origins you use.

  Neither check protects an open server reached over a LAN address, a published container port, or a Unix socket, or behind a proxy that removes or rewrites `Origin`. Set a token there. An allowlist also stops web pages, provided the proxy passes `Origin` on unchanged, but it does not stop other machines, which need not send one.

The first two default to off; stdio is never affected — its trust model is the user launching the process.

An empty token means *no authentication*, so check that the variable is actually set:

```go
token := os.Getenv("MCP_TOKEN")
if token == "" {
    log.Fatal("MCP_TOKEN is not set")
}
srv.SetAuthToken(token)
srv.SetAllowedOrigins([]string{"https://claude.ai"})
```

#### OAuth resource server (RFC 9728)

For OAuth-protected deployments, plug in your own token validation and advertise where clients find the authorization server. go-mcp stays dependency-free: it validates nothing itself, you bring the verifier.

- `srv.SetAuthFunc(fn func(r *http.Request) bool)` — custom authenticator run on every HTTP request. When set it **wins over** `SetAuthToken` (the static token is not consulted); returning `false` yields `401`. `nil` restores the default. Setting it also turns off the Host check above (not the `Origin` one), so it must demand a credential that a web page cannot supply: never accept a request because it comes from a local address.
- `srv.SetResourceMetadataURL(url string)` — adds `resource_metadata="<url>"` to the `WWW-Authenticate: Bearer realm="mcp"` header of every `401`, so clients can discover the authorization server. Empty restores the plain challenge.
- `srv.SetProtectedResourceMetadata(meta map[string]any)` — serves `meta` as JSON on `GET /.well-known/oauth-protected-resource`. The endpoint is public: it skips the auth, Origin, and Host checks. `nil` (default) disables it.

```go
srv.SetAuthFunc(func(r *http.Request) bool {
    return verifyJWT(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) // your validator
})
srv.SetResourceMetadataURL("https://mcp.example.com/.well-known/oauth-protected-resource")
srv.SetProtectedResourceMetadata(map[string]any{
    "resource":              "https://mcp.example.com",
    "authorization_servers": []string{"https://auth.example.com"},
})
```

Flow: the client calls without a token, gets `401` with `resource_metadata`, fetches the well-known document, talks to the listed authorization server to obtain a token, and retries.

#### Client authentication and `AuthError`

`HTTPClient` (from `NewHTTPClient` / `NewHTTPClientWithToken`) supports per-request credentials:

- `c.SetAuthProvider(fn func() string)` / chainable `c.WithAuthHeader(fn)` — `fn` returns the full `Authorization` header value (e.g. `"Bearer abc"`), used verbatim on every request. It wins over the static token from `NewHTTPClientWithToken`; an empty return falls back to the static token; `nil` clears the provider.
- A `401` response is returned as a typed `*gomcp.AuthError` with `ResourceMetadata` (from the challenge, empty if absent) and `Body`. `errors.Is(err, gomcp.ErrUnauthorized)` matches any `*AuthError`.

```go
c := gomcp.NewHTTPClient("https://mcp.example.com").
    WithAuthHeader(func() string { return "Bearer " + tokenStore.Current() })

_, err := c.ListTools(ctx)
var ae *gomcp.AuthError
if errors.As(err, &ae) {
    // ae.ResourceMetadata points at the protected-resource document:
    // fetch it, run your OAuth flow, update tokenStore, then retry.
    log.Printf("auth required, metadata at %s", ae.ResourceMetadata)
} else if errors.Is(err, gomcp.ErrUnauthorized) {
    log.Print("unauthorized")
}
```

### `srv.SetInstructions(text string)`

Optional natural-language guidance returned by `initialize` and `server/discover`.

### `gomcp.SafeJoin(root, userPath string) (string, error)`

Resolves a model-supplied path against a root directory and rejects traversal, absolute escapes, and symlink escapes, including symlinked parents of files that do not exist yet and dangling links. Returns the path with symlinks resolved, so do not compare it textually with an unresolved `root`.

The check happens before you open the file. If someone hostile can create symlinks inside `root` while you run, use [`os.OpenRoot`](https://pkg.go.dev/os#OpenRoot) instead. Prefer it on Windows too, where `SafeJoin` does not resolve directory junctions.

### `srv.RunContext(ctx) error` / `srv.RunWithIOContext(ctx, r, w) error`

Same as `Run` / `RunWithIO`, but handler invocations inherit `ctx`. Set `Server.HandlerTimeout` to bound a single handler.

---

## Protocol Support

Default protocol version: **2026-07-28**. Legacy clients that still send `initialize` keep working — the server echoes `2024-11-05`, `2025-03-26`, `2025-06-18`, or `2025-11-25` when asked, and offers `2025-11-25` otherwise. `initialize` never negotiates `2026-07-28`, which has no handshake.

A `2026-07-28` request declares itself in `params._meta` with `io.modelcontextprotocol/protocolVersion` and `io.modelcontextprotocol/clientCapabilities`; both are required.

| Method | Description |
|--------|-------------|
| `server/discover` | 2026-07-28 capability probe — versions, identity, cache hints |
| `initialize` | Legacy handshake — reports server name, version, capabilities |
| `notifications/initialized` | Consumed silently |
| `ping` | Liveness check (older clients only; like `initialize`, it is `-32601` for `2026-07-28`) |
| `tools/list` | Returns metadata for all registered tools (deterministic order, optional cursor) |
| `tools/call` | Dispatches a call to the matching tool handler |
| `resources/list` | Returns metadata for all registered resources |
| `resources/read` | Reads a resource by URI |
| `resources/templates/list` | Empty catalog (spec-compliant; templates are not registered yet) |
| `prompts/list` | Returns metadata for all registered prompts |
| `prompts/get` | Builds a prompt from arguments |

2026-only result fields (`resultType`, `ttlMs`, `cacheScope`, `_meta`) are emitted only when the client declares protocol version `2026-07-28`. Older clients keep seeing the pre-2026 JSON shape. `cacheScope` defaults to `private` when HTTP auth is configured and `public` otherwise.

Not implemented: `subscriptions/listen`, resource templates, and cancelling a running handler over stdio (messages are handled one at a time; bound handlers with `HandlerTimeout`).

---

## Why Go?

- **Single binary** — compile, ship, run. No runtime, no `node_modules`.
- **Cold start < 1ms** — critical for MCP servers spawned per-session by AI clients.
- **~5 MB RSS** — a full MCP server with tools, resources, and prompts runs in under 5 MB.
- **Zero dependencies** — `encoding/json`, `context`, `io`, `os`. That's it.
- **Go's concurrency** — run blocking operations (DB queries, HTTP calls, subprocesses) without blocking the event loop.

---

## Examples

Every example is a working MCP server you can compile and connect to Claude Desktop:

| Example | Description | File |
|---------|-------------|------|
| Greeter | Hello World: tool + resource + prompt | [`examples/greet/main.go`](examples/greet/main.go) |
| DB Explorer | Safe read-only PostgreSQL access | [`examples/db-explorer/main.go`](examples/db-explorer/main.go) |
| System Monitor | Expose CPU, memory, disk as resources | [`examples/sys-monitor/main.go`](examples/sys-monitor/main.go) |
| FS Navigator | Scoped filesystem read/write | [`examples/fs-navigator/main.go`](examples/fs-navigator/main.go) |

```bash
# Build and test any example
cd examples/greet
go build -o greeter .
echo '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' | ./greeter
```

---

## License

MIT
