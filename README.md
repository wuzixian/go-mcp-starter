# go-mcp-starter

A minimal, production-ready Go [Model Context Protocol (MCP)](https://modelcontextprotocol.io/) server starter built on the official [`github.com/modelcontextprotocol/go-sdk`](https://github.com/modelcontextprotocol/go-sdk).

## Capabilities

- **Dual Transports**:
  - **Stdio Transport** (default): Serves MCP over `stdin`/`stdout` with JSON-RPC framing.
  - **Streamable HTTP Transport**: Built on the official SDK's `mcp.NewStreamableHTTPHandler` mounted at `/mcp`, defaulting to stateless mode for horizontal container scaling, plus an unauthenticated `GET /healthz` probe.
- **Unified Configuration**: Supports CLI flags and environment variables with deterministic precedence (`CLI flags > environment variables > defaults`).
- **Bearer Token Authentication**: Optional constant-time (`crypto/subtle.ConstantTimeCompare`) `Authorization: Bearer <token>` middleware on `/mcp` returning `401 Unauthorized` with `WWW-Authenticate: Bearer` on failure, and emitting a clear warning to `stderr` when running HTTP mode without a token.
- **Production HTTP Hygiene**: Configures `ReadHeaderTimeout` and `IdleTimeout` (leaving `WriteTimeout` unbounded for streaming responses) and shuts down gracefully on `SIGINT`/`SIGTERM`.
- **Stderr-Only Structured Logging**: Uses `log/slog` (JSON format) written strictly to `stderr` so `stdout` is never polluted.
- **`health_check` Tool**: Minimal typed tool with inferred JSON input/output schemas and optional `echo` parameter, returning structured `status`, `service`, `version`, `timestamp` (UTC RFC3339), and `echo`.
- **Automated Tests**: Unit tests for configuration, Bearer middleware, `/healthz`, graceful shutdown, and end-to-end client/server integration tests for both In-Memory and Streamable HTTP (`mcp.StreamableClientTransport`).

## Project Layout

```text
.
├── cmd/
│   └── server/
│       └── main.go              # CLI entrypoint, signal handling, transport dispatch
└── internal/
    ├── config/
    │   ├── config.go            # CLI flag & environment configuration loader
    │   └── config_test.go       # Configuration precedence & validation tests
    ├── server/
    │   ├── server.go            # MCP server construction, tool registration, handlers
    │   └── server_test.go       # In-memory client/server integration tests
    └── transport/
        ├── auth.go              # Constant-time Bearer token auth middleware
        ├── auth_test.go         # Bearer middleware unit tests
        ├── http.go              # Streamable HTTP handler, /healthz, graceful server
        └── http_test.go         # HTTP unit tests & Streamable HTTP E2E tests
```

## Prerequisites

- Go 1.24+

## Configuration

CLI flags always take precedence over environment variables.

| CLI Flag | Environment Variable | Default | Description |
| --- | --- | --- | --- |
| `--transport` | `MCP_TRANSPORT` | `stdio` | Transport mode: `stdio` or `http` |
| `--addr` | `MCP_ADDR` | `:8080` | Listen address when running in `http` mode |
| `--auth-token` | `MCP_AUTH_TOKEN` | *(empty)* | Optional Bearer token required on `/mcp` in `http` mode |
| `--stateless` | `MCP_STATELESS` | `true` | Run Streamable HTTP in stateless mode for horizontal scaling |
| `--log-level` | `MCP_LOG_LEVEL` | `info` | Structured log level on `stderr`: `debug`, `info`, `warn`, `error` |

## Local Usage

### 1. Run in Stdio Mode (Default)

```bash
go run ./cmd/server
```

Enable debug logs on `stderr`:

```bash
MCP_LOG_LEVEL=debug go run ./cmd/server
```

### 2. Run in Streamable HTTP Mode

Start with Bearer Token authentication (recommended for shared or production environments):

```bash
MCP_TRANSPORT=http \
MCP_ADDR=:8080 \
MCP_AUTH_TOKEN=replace-with-strong-secret \
go run ./cmd/server
```

Or pass configuration via CLI flags (overrides environment variables):

```bash
go run ./cmd/server \
  --transport http \
  --addr :8080 \
  --auth-token replace-with-strong-secret \
  --stateless=true
```

Start in local development mode without authentication (prints a warning to `stderr`):

```bash
go run ./cmd/server --transport http --addr 127.0.0.1:8080
```

Verify the unauthenticated health probe:

```bash
curl -s http://127.0.0.1:8080/healthz
```

### Build

```bash
go build -o bin/go-mcp-starter ./cmd/server
```

### Verify & Test

```bash
go vet ./...
go test -v -race ./...
```

## Example MCP Client Configurations

### Stdio Client

```json
{
  "mcpServers": {
    "go-mcp-starter": {
      "command": "/path/to/go-mcp-starter",
      "env": {
        "MCP_LOG_LEVEL": "info"
      }
    }
  }
}
```

### Streamable HTTP Client (with Bearer Token)

```json
{
  "mcpServers": {
    "go-mcp-starter-http": {
      "type": "http",
      "url": "http://127.0.0.1:8080/mcp",
      "headers": {
        "Authorization": "Bearer replace-with-strong-secret"
      }
    }
  }
}
```
