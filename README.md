# go-mcp-starter

A minimal, production-ready Go [Model Context Protocol (MCP)](https://modelcontextprotocol.io/) server starter built on the official [`github.com/modelcontextprotocol/go-sdk`](https://github.com/modelcontextprotocol/go-sdk).

## Capabilities

- **Dual Transports**:
  - **Stdio Transport** (default): Serves MCP over `stdin`/`stdout` with JSON-RPC framing.
  - **Streamable HTTP Transport**: Built on the official SDK's `mcp.NewStreamableHTTPHandler` mounted at `/mcp`, defaulting to stateless mode for horizontal container scaling, plus an unauthenticated `GET /healthz` probe.
- **Unified Configuration**: Supports CLI flags and environment variables with deterministic precedence (`CLI flags > environment variables > defaults`).
- **Bearer Token Authentication**: Optional constant-time (`crypto/subtle.ConstantTimeCompare`) `Authorization: Bearer <token>` middleware on `/mcp` returning `401 Unauthorized` with `WWW-Authenticate: Bearer` on failure, and emitting a clear warning to `stderr` when running HTTP mode without a token.
- **Production HTTP Hygiene**: Configures `ReadHeaderTimeout` and `IdleTimeout` (leaving `WriteTimeout` unbounded for streaming responses) and shuts down gracefully on `SIGINT`/`SIGTERM` (including closing PostgreSQL pools cleanly).
- **Stderr-Only Structured Logging**: Uses `log/slog` (JSON format) written strictly to `stderr` so `stdout` is never polluted.
- **Zero-Dependency Default Startup + Opt-in Production Tools**:
  - **`health_check`** (always enabled): Liveness and metadata verification tool.
  - **`query_postgres`** (enabled when `MCP_POSTGRES_DSN` / `--postgres-dsn` is set): Multi-layer read-only PostgreSQL query tool backed by `pgx/v5/stdlib`.
  - **`call_rest_api`** (enabled when `MCP_ALLOWED_HOSTS` / `--allowed-hosts` is set): Allowlisted, anti-SSRF external REST API proxy tool.
- **Automated Tests**: Race-tested unit and integration tests covering configuration, Bearer auth, Streamable HTTP E2E, SQL injection/read-only enforcement, SSRF/redirect/retry protections, and MCP tool invocation without requiring live external services.

## Project Layout

```text
.
├── cmd/
│   └── server/
│       └── main.go              # CLI entrypoint, resource lifecycle, signal handling, transport dispatch
└── internal/
    ├── config/
    │   ├── config.go            # CLI flag & environment configuration loader
    │   └── config_test.go       # Configuration precedence & validation tests
    ├── server/
    │   ├── server.go            # MCP server construction & conditional tool registration
    │   └── server_test.go       # In-memory client/server integration tests
    ├── tools/
    │   ├── postgres.go          # Read-only PostgreSQL query tool (pgx/v5/stdlib)
    │   ├── postgres_test.go     # SQL safety, ReadOnly tx, truncation & timeout unit tests
    │   ├── rest.go              # Allowlisted + anti-SSRF REST API proxy tool
    │   └── rest_test.go         # Allowlist, SSRF, redirect, truncation, retry & timeout tests
    └── transport/
        ├── auth.go              # Constant-time Bearer token auth middleware
        ├── auth_test.go         # Bearer middleware unit tests
        ├── http.go              # Streamable HTTP handler, /healthz, graceful server
        └── http_test.go         # HTTP unit tests & Streamable HTTP E2E tests
```

## Prerequisites

- Go 1.24+

## Configuration

CLI flags always take precedence over environment variables. Leaving `MCP_POSTGRES_DSN` and `MCP_ALLOWED_HOSTS` unset starts the server with only `health_check` and zero external dependencies.

| CLI Flag | Environment Variable | Default | Description |
| --- | --- | --- | --- |
| `--transport` | `MCP_TRANSPORT` | `stdio` | Transport mode: `stdio` or `http` |
| `--addr` | `MCP_ADDR` | `:8080` | Listen address when running in `http` mode |
| `--auth-token` | `MCP_AUTH_TOKEN` | *(empty)* | Optional Bearer token required on `/mcp` in `http` mode |
| `--stateless` | `MCP_STATELESS` | `true` | Run Streamable HTTP in stateless mode for horizontal scaling |
| `--log-level` | `MCP_LOG_LEVEL` | `info` | Structured log level on `stderr`: `debug`, `info`, `warn`, `error` |
| `--postgres-dsn` | `MCP_POSTGRES_DSN` | *(empty)* | Optional PostgreSQL DSN; registers `query_postgres` when non-empty |
| `--pg-max-rows` | `MCP_PG_MAX_ROWS` | `100` | Maximum rows returned by `query_postgres` (`1`–`1000`) |
| `--pg-query-timeout` | `MCP_PG_QUERY_TIMEOUT` | `5s` | Execution timeout for `query_postgres` queries |
| `--allowed-hosts` | `MCP_ALLOWED_HOSTS` | *(empty)* | Optional comma-separated host allowlist (e.g., `api.github.com,httpbin.org`); registers `call_rest_api` when non-empty |
| `--http-timeout` | `MCP_HTTP_TIMEOUT` | `10s` | Total request timeout for `call_rest_api` |
| `--http-max-body-bytes` | `MCP_HTTP_MAX_BODY_BYTES` | `1048576` | Maximum response body size in bytes read by `call_rest_api` (default 1 MiB) |

## Built-in Tools

### 1. `health_check` (Always Registered)

Returns server liveness metadata (`status`, `service`, `version`, UTC RFC3339 `timestamp`, and optional `echo`).

### 2. `query_postgres` (Enabled via `MCP_POSTGRES_DSN`)

Executes read-only PostgreSQL queries with three independent safety layers:

- **Lexical SQL Validation**: Strips `--` line comments and nested `/* ... */` block comments while respecting string literals (`'...'`, `E'...'`, `$$...$$`) and double-quoted identifiers. Rejects multi-statement semicolon chaining, restricts statements to `SELECT`, `WITH ... SELECT`, or `EXPLAIN`, and blocks all write/DDL/DCL keywords (`INSERT`, `UPDATE`, `DELETE`, `DROP`, `ALTER`, `CREATE`, `TRUNCATE`, `GRANT`, `REVOKE`, `COPY`, `CALL`, `DO`, `MERGE`, `INTO`) anywhere in the query—including inside CTEs such as `WITH x AS (DELETE ...)`.
- **Database Transaction Read-Only Enforcement**: Every query runs inside `sql.TxOptions{ReadOnly: true}` and is rolled back on exit.
- **Timeout & Row Cap**: Enforces `context.WithTimeout` (`MCP_PG_QUERY_TIMEOUT`) and truncates results beyond `MCP_PG_MAX_ROWS` (or a smaller per-call `max_rows`), setting `truncated: true`.

Example `tools/call` arguments:

```json
{
  "sql": "WITH recent AS (SELECT id, email, created_at FROM users ORDER BY id DESC) SELECT * FROM recent",
  "max_rows": 50
}
```

Example structured JSON response:

```json
{
  "columns": ["id", "email", "created_at"],
  "rows": [
    {
      "id": 42,
      "email": "alice@example.com",
      "created_at": "2026-12-29T08:00:00Z"
    }
  ],
  "row_count": 1,
  "truncated": false,
  "duration_ms": 4
}
```

### 3. `call_rest_api` (Enabled via `MCP_ALLOWED_HOSTS`)

Proxies HTTP(S) REST API requests (`GET`, `POST`, `PUT`, `PATCH`, `DELETE`; defaults to `GET`) with strict production safeguards:

- **Strict Scheme & Host Allowlist**: Only `http` and `https` URLs without userinfo are accepted; the target host must strictly match `MCP_ALLOWED_HOSTS` (case-insensitive).
- **Anti-SSRF `DialContext` & Redirect Validation**: Disables environment proxies, resolves target IPs in a custom `DialContext`, blocks private, loopback, link-local, unspecified, multicast, CGNAT, NAT64, and IPv4-mapped private IPv6 addresses (`127.0.0.0/8`, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `169.254.0.0/16`, `100.64.0.0/10`, `::1`, `fc00::/7`, `fe80::/10`, etc.), dials the validated IP directly to prevent DNS rebinding, and re-validates every HTTP redirect target against the scheme and host allowlist.
- **Timeout, OOM Protection & GET Retry**: Enforces `MCP_HTTP_TIMEOUT`, caps response body reads with `io.LimitReader` (`MCP_HTTP_MAX_BODY_BYTES`, setting `truncated: true` when exceeded), and retries `GET` requests once after a short backoff on transient network errors or `502`/`503`/`504` responses.

Example `tools/call` arguments:

```json
{
  "method": "GET",
  "url": "https://api.github.com/repos/modelcontextprotocol/go-sdk",
  "headers": {
    "Accept": "application/vnd.github+json",
    "User-Agent": "go-mcp-starter"
  }
}
```

Example structured JSON response:

```json
{
  "status_code": 200,
  "content_type": "application/json; charset=utf-8",
  "body": "{\"full_name\":\"modelcontextprotocol/go-sdk\"}",
  "truncated": false,
  "duration_ms": 142
}
```

## Local Usage

### 1. Run in Stdio Mode (Default, Zero External Dependencies)

```bash
go run ./cmd/server
```

Enable `query_postgres` and `call_rest_api`:

```bash
MCP_POSTGRES_DSN="postgres://readonly_user:secret@127.0.0.1:5432/app?sslmode=disable" \
MCP_PG_MAX_ROWS=100 \
MCP_PG_QUERY_TIMEOUT=5s \
MCP_ALLOWED_HOSTS="api.github.com,httpbin.org" \
MCP_HTTP_TIMEOUT=10s \
MCP_HTTP_MAX_BODY_BYTES=1048576 \
go run ./cmd/server
```

### 2. Run in Streamable HTTP Mode

Start with Bearer Token authentication (recommended for shared or production environments):

```bash
MCP_TRANSPORT=http \
MCP_ADDR=:8080 \
MCP_AUTH_TOKEN=replace-with-strong-secret \
MCP_ALLOWED_HOSTS="api.github.com,httpbin.org" \
go run ./cmd/server
```

Or pass configuration via CLI flags (overrides environment variables):

```bash
go run ./cmd/server \
  --transport http \
  --addr :8080 \
  --auth-token replace-with-strong-secret \
  --stateless=true \
  --allowed-hosts api.github.com,httpbin.org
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
        "MCP_LOG_LEVEL": "info",
        "MCP_ALLOWED_HOSTS": "api.github.com,httpbin.org"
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
