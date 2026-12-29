# go-mcp-starter

**English** | [简体中文](README_ZH.md)

**Production-Ready Go Model Context Protocol (MCP) Server Starter** built on the official [`github.com/modelcontextprotocol/go-sdk`](https://github.com/modelcontextprotocol/go-sdk).

> Ship secure, observable, horizontally scalable Go MCP servers out of the box—complete with dual transports (Stdio & Streamable HTTP), constant-time Bearer auth, panic recovery, secret-safe structured logging, multi-layer read-only PostgreSQL querying, anti-SSRF REST proxying, and a 30-second Docker Compose demo stack.

---

## Highlights

- **Dual Transport (Stdio + Streamable HTTP)**: Runs natively over `stdin`/`stdout` for local desktop/IDE clients or over the official SDK's Streamable HTTP transport (`/mcp`, stateless by default for horizontal scaling) with an unauthenticated `GET /healthz` probe.
- **Constant-Time Bearer Authentication**: Protects `/mcp` using fixed-length SHA-256 `crypto/subtle.ConstantTimeCompare` against RFC 9110 case-insensitive `Bearer` schemes while rejecting duplicate `Authorization` headers, returns `401 Unauthorized` with `WWW-Authenticate: Bearer`, and logs an explicit warning when HTTP mode is started without a token.
- **Production Middleware & Panic Safety**:
  - **Dual-Layer Panic Recovery**: Both the HTTP layer (`RecoveryMiddleware`, returning generic `500` JSON) and the MCP protocol layer (`AddReceivingMiddleware`, returning sanitized JSON-RPC `-32603` internal errors across Stdio and Streamable HTTP) catch handler panics and log stack traces via `slog` to `stderr` without leaking internals.
  - **Secret-Safe Request Logging**: Records `method`, `path`, `status`, `duration_ms`, and `remote_addr` as JSON to `stderr` while never logging `Authorization`, cookies, API keys, or query strings; preserves `http.Flusher` / `http.ResponseController` for SSE streaming.
- **Multi-Layer Read-Only PostgreSQL (`query_postgres`)**: Opt-in tool backed by `pgx/v5/stdlib` combining DSN protocol hardening (blocking `simple_protocol` and disabled `standard_conforming_strings`), lexical SQL validation, `sql.TxOptions{ReadOnly: true}` transactions, query timeouts, row and result-byte caps (default 4 MiB), and least-privilege DB role isolation in Docker Compose.
- **Anti-SSRF REST API Proxy (`call_rest_api`)**: Opt-in outbound HTTP(S) tool enforcing strict host allowlists, proxy-bypass prevention, custom `DialContext` private/link-local/loopback/CGNAT/NAT64 IP blocking, DNS-rebinding defense, redirect allowlist re-validation, response body caps, and single-retry backoff for transient `GET` failures.
- **Graceful Shutdown & Container Hardening**: Safe HTTP timeouts (`ReadHeaderTimeout`, `IdleTimeout`, unbounded `WriteTimeout` for SSE), clean `SIGINT`/`SIGTERM` draining (closing active stateful MCP SSE sessions via `RegisterOnShutdown`, HTTP server drain, PostgreSQL pool close, and `stop_grace_period: 15s`), and a minimal non-root Alpine multi-stage Dockerfile with `HEALTHCHECK`.

---

## Architecture

### System Overview

```mermaid
flowchart LR
    subgraph Clients["MCP Clients"]
        IDE["Cursor / Claude Desktop<br/>(Stdio or HTTP)"]
        APP["Remote Agent / Gateway<br/>(Streamable HTTP + Bearer)"]
    end

    subgraph Server["go-mcp-starter (Go 1.26 + Official MCP Go SDK)"]
        direction TB
        STDIO["Stdio Transport<br/>(JSON-RPC over stdin/stdout)"]

        subgraph HTTP["Streamable HTTP Server (127.0.0.1:8080)"]
            LOG["RequestLoggingMiddleware<br/>(JSON stderr, zero secrets)"]
            REC["RecoveryMiddleware<br/>(stack to stderr, generic 500)"]
            HEALTH["GET /healthz<br/>(unauthenticated probe)"]
            AUTH["BearerAuthMiddleware<br/>(RFC 9110 Bearer + SHA-256 compare)"]
            MCPH["StreamableHTTPHandler<br/>(POST/GET /mcp, stateless)"]
            LOG --> REC
            REC --> HEALTH
            REC --> AUTH --> MCPH
        end

        CORE["MCP Server Core<br/>(Panic Recovery + Flags > Env > Defaults)"]

        subgraph Tools["Registered Tools"]
            T1["health_check<br/>(always enabled)"]
            T2["query_postgres<br/>(SQL guard + ReadOnly Tx + row/byte/time cap)"]
            T3["call_rest_api<br/>(Host allowlist + Anti-SSRF DialContext)"]
        end

        STDIO --> CORE
        MCPH --> CORE
        CORE --> T1
        CORE --> T2
        CORE --> T3
    end

    subgraph External["Downstream Dependencies (Opt-in)"]
        PG[("PostgreSQL<br/>(mcp_readonly role)")]
        API["Allowlisted REST APIs<br/>(e.g., api.github.com)"]
    end

    IDE -.->|"Stdio"| STDIO
    IDE -.->|"HTTP"| LOG
    APP -->|"HTTPS / HTTP"| LOG
    T2 -->|"pgx/v5 ReadOnly Tx"| PG
    T3 -->|"Validated Public IP"| API
```

### End-to-End Request Flow

Streamable HTTP `POST /mcp` (`tools/call`) lifecycle from client request through HTTP middleware, constant-time Bearer authentication, MCP protocol-level panic recovery, tool execution, and redacted `stderr` logging:

```mermaid
sequenceDiagram
    autonumber
    participant Client as MCP Client
    participant Log as RequestLogging<br/>Middleware
    participant Rec as Recovery<br/>Middleware
    participant Auth as BearerAuth<br/>Middleware
    participant HTTP as StreamableHTTP<br/>Handler
    participant MCP as MCP Receiving<br/>Middleware
    participant Tool as Tool Handler
    participant Down as Downstream

    Client->>Log: POST /mcp<br/>(Bearer token, tools/call)
    Log->>Rec: Wrap statusResponseWriter<br/>(preserves Flusher)
    Rec->>Auth: Guard HTTP panics<br/>(stderr stack, 500 JSON)
    Auth->>Auth: Single Bearer header +<br/>SHA-256 constant-time check

    alt Missing or invalid Bearer token
        Auth-->>Log: 401 Unauthorized<br/>(WWW-Authenticate Bearer)
        Note over Log: Redacted JSON log to stderr<br/>(no headers, tokens, or queries)
        Log-->>Client: 401 Unauthorized JSON
    else Valid Bearer token
        Auth->>HTTP: Forward authenticated POST /mcp
        HTTP->>MCP: Route JSON-RPC tools/call<br/>(stateless by default)
        MCP->>Tool: Invoke tool with protocol panic<br/>recovery (-32603 on panic)

        alt query_postgres
            Tool->>Down: Validate SQL + BeginTx(ReadOnly)<br/>against PostgreSQL
            Down-->>Tool: Rows within timeout, max_rows &<br/>4 MiB cap (early query cancel + Rollback)
        else call_rest_api
            Tool->>Down: Allowlist + Anti-SSRF DialContext<br/>to allowlisted REST API
            Down-->>Tool: Response via redirect checks,<br/>LimitReader cap & 1 GET retry
        end

        Tool-->>MCP: Structured JSON output
        MCP-->>HTTP: JSON-RPC result<br/>(or sanitized -32603 error)
        HTTP-->>Log: HTTP 200 structured JSON
        Note over Log: Redacted JSON log to stderr<br/>(method, path, status,<br/>duration_ms, remote_addr)
        Log-->>Client: HTTP 200 structured JSON
    end
```

---

## 30-Second Quick Start (Docker Compose)

Spin up a seeded PostgreSQL database (`customers` and `orders` tables + least-privilege `mcp_readonly` role) alongside `go-mcp-starter` running in Streamable HTTP mode with Bearer authentication, `query_postgres`, and `call_rest_api` enabled:

```bash
# 1. (Optional) Copy and customize environment variables
cp .env.example .env

# 2. Build and launch PostgreSQL + go-mcp-starter
docker compose up -d --build

# 3. Verify server health (unauthenticated)
curl -s http://127.0.0.1:8080/healthz
# {"status":"ok","service":"go-mcp-starter","version":"0.1.0","timestamp":"..."}
```

Test an authenticated MCP JSON-RPC `tools/list` call against `/mcp`:

```bash
curl -sS -X POST http://127.0.0.1:8080/mcp \
  -H "Authorization: Bearer demo-dev-token-change-me" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'
```

Run a read-only SQL query against the seeded demo tables via `query_postgres`:

```bash
curl -sS -X POST http://127.0.0.1:8080/mcp \
  -H "Authorization: Bearer demo-dev-token-change-me" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{
    "jsonrpc": "2.0",
    "id": 2,
    "method": "tools/call",
    "params": {
      "name": "query_postgres",
      "arguments": {
        "sql": "SELECT c.name, c.tier, COUNT(o.id) AS order_count, SUM(o.amount_cents) AS total_cents FROM customers c JOIN orders o ON o.customer_id = c.id GROUP BY c.id ORDER BY total_cents DESC",
        "max_rows": 10
      }
    }
  }'
```

Tear down the demo stack when finished:

```bash
docker compose down
# Add -v to also remove the demo PostgreSQL volume: docker compose down -v
```

---

## Connecting Cursor & Claude Desktop

Ready-to-copy client configuration files are provided under [`examples/`](examples/):

### Option A: Streamable HTTP (Recommended with Docker Compose / Remote Deployments)

Copy [`examples/mcp.http.json`](examples/mcp.http.json) into Cursor (`.cursor/mcp.json` or global Cursor MCP settings) or your MCP HTTP client:

```json
{
  "mcpServers": {
    "go-mcp-starter-http": {
      "type": "http",
      "url": "http://127.0.0.1:8080/mcp",
      "headers": {
        "Authorization": "Bearer demo-dev-token-change-me"
      }
    }
  }
}
```

### Option B: Local Stdio Binary (Cursor & Claude Desktop)

1. Build the local binary:
   ```bash
   make build
   ```
2. Copy [`examples/mcp.stdio.json`](examples/mcp.stdio.json) into Claude Desktop (`~/Library/Application Support/Claude/claude_desktop_config.json` on macOS or `%APPDATA%\Claude\claude_desktop_config.json` on Windows) or Cursor (`.cursor/mcp.json`) and update `"command"` to your absolute binary path:

```json
{
  "mcpServers": {
    "go-mcp-starter": {
      "command": "/absolute/path/to/go-mcp-starter/bin/go-mcp-starter",
      "args": [
        "--transport",
        "stdio"
      ],
      "env": {
        "MCP_LOG_LEVEL": "info",
        "MCP_POSTGRES_DSN": "postgres://mcp_readonly:mcp_readonly_pass@127.0.0.1:5432/demo_shop?sslmode=disable",
        "MCP_PG_MAX_ROWS": "100",
        "MCP_PG_MAX_RESULT_BYTES": "4194304",
        "MCP_PG_QUERY_TIMEOUT": "5s",
        "MCP_ALLOWED_HOSTS": "api.github.com,httpbin.org",
        "MCP_HTTP_TIMEOUT": "10s",
        "MCP_HTTP_MAX_BODY_BYTES": "1048576"
      }
    }
  }
}
```

> **Tip**: Leaving `MCP_POSTGRES_DSN` and `MCP_ALLOWED_HOSTS` empty starts the server with zero external dependencies and registers only `health_check`.

---

## Configuration Reference

Configuration precedence is strictly deterministic: **CLI flags > Environment variables > Built-in defaults**.

| Environment Variable | CLI Flag | Default | Description |
| --- | --- | --- | --- |
| `MCP_TRANSPORT` | `--transport` | `stdio` | Transport mode: `stdio` or `http` |
| `MCP_ADDR` | `--addr` | `127.0.0.1:8080` | TCP listen address when `MCP_TRANSPORT=http` (loopback only by default; set `:8080` with `MCP_AUTH_TOKEN` for container/public deployments) |
| `MCP_AUTH_TOKEN` | `--auth-token` | *(empty)* | Optional Bearer token required for `/mcp` requests in `http` mode |
| `MCP_STATELESS` | `--stateless` | `true` | Run Streamable HTTP in stateless mode for horizontal container scaling |
| `MCP_LOG_LEVEL` | `--log-level` | `info` | Structured JSON log level on `stderr`: `debug`, `info`, `warn`, `error` |
| `MCP_POSTGRES_DSN` | `--postgres-dsn` | *(empty)* | PostgreSQL connection string; enables `query_postgres` when non-empty |
| `MCP_PG_MAX_ROWS` | `--pg-max-rows` | `100` | Maximum rows returned by `query_postgres` (`1`–`1000`) |
| `MCP_PG_MAX_RESULT_BYTES` | `--pg-max-result-bytes` | `4194304` | Maximum serialized result bytes returned by `query_postgres` (`1`–`16777216`, default 4 MiB) |
| `MCP_PG_QUERY_TIMEOUT` | `--pg-query-timeout` | `5s` | Execution timeout for `query_postgres` queries |
| `MCP_ALLOWED_HOSTS` | `--allowed-hosts` | *(empty)* | Comma-separated bare hosts or `host:port` allowlist (e.g., `api.github.com,httpbin.org`); enables `call_rest_api` when non-empty |
| `MCP_HTTP_TIMEOUT` | `--http-timeout` | `10s` | Total request timeout for `call_rest_api` |
| `MCP_HTTP_MAX_BODY_BYTES` | `--http-max-body-bytes` | `1048576` | Maximum response body size in bytes read by `call_rest_api` (`1`–`10485760`, default 1 MiB) |

Docker Compose also reads `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`, and `MCP_PORT` from `.env` (see [`.env.example`](.env.example)).

---

## Built-in Tools

### 1. `health_check` *(always registered)*

Verifies server liveness and returns structured metadata (`status`, `service`, `version`, UTC RFC3339 `timestamp`, and optional `echo`).

### 2. `query_postgres` *(enabled via `MCP_POSTGRES_DSN`)*

Executes read-only SQL queries and returns structured columns, rows, row count, truncation flag, and execution duration.

```json
// Arguments
{
  "sql": "SELECT id, name, tier FROM customers WHERE tier = 'enterprise' ORDER BY id",
  "max_rows": 25
}

// Structured Output
{
  "columns": ["id", "name", "tier"],
  "rows": [
    { "id": 1, "name": "Alice Chen", "tier": "enterprise" },
    { "id": 3, "name": "Carol Okafor", "tier": "enterprise" }
  ],
  "row_count": 2,
  "truncated": false,
  "duration_ms": 3
}
```

### 3. `call_rest_api` *(enabled via `MCP_ALLOWED_HOSTS`)*

Proxies `GET`, `POST`, `PUT`, `PATCH`, or `DELETE` requests strictly to allowlisted external hosts.

```json
// Arguments
{
  "method": "GET",
  "url": "https://api.github.com/repos/modelcontextprotocol/go-sdk",
  "headers": {
    "Accept": "application/vnd.github+json",
    "User-Agent": "go-mcp-starter"
  }
}

// Structured Output
{
  "status_code": 200,
  "content_type": "application/json; charset=utf-8",
  "body": "{\"full_name\":\"modelcontextprotocol/go-sdk\"}",
  "truncated": false,
  "duration_ms": 142
}
```

---

## Security Design

### Defense-in-Depth Security Flows

Parallel request-hardening pipelines enforced by `query_postgres` and `call_rest_api`:

```mermaid
flowchart TB
    subgraph PG["query_postgres — 4-Layer Read-Only Guard"]
        direction TB
        PG_IN(["SQL Input"])
        PG1["DSN & SQL Pre-Check<br/>Block simple_protocol, max 64 KiB & NUL"]
        PG2["Layer 1: Lexical SQL Validator<br/>Strip comments & dollar-quoted strings<br/>Block multi-statements, write keywords,<br/>dangerous functions & row locks"]
        PG3["Layer 2: Read-Only Transaction<br/>sql.TxOptions{ReadOnly: true}<br/>Always defer tx.Rollback()"]
        PG4["Layer 3: Timeout, Row & Byte Caps<br/>context.WithTimeout, max_rows & 4 MiB cap<br/>Early query cancel on truncation"]
        PG5[("Layer 4: mcp_readonly DB Role<br/>Least-privilege SELECT-only grants")]
        PG_ERR["Reject Query<br/>Error + stderr warn log"]

        PG_IN --> PG1
        PG1 -->|"Pass"| PG2
        PG1 -->|"Fail"| PG_ERR
        PG2 -->|"SELECT / WITH / EXPLAIN"| PG3
        PG2 -->|"Blocked"| PG_ERR
        PG3 --> PG4 --> PG5
    end

    subgraph REST["call_rest_api — Anti-SSRF Guard"]
        direction TB
        REST_IN(["HTTP Request Input"])
        R1["Method, Header, Scheme & Host Allowlist<br/>GET/POST/PUT/PATCH/DELETE, http/https<br/>No userinfo or Host override<br/>MCP_ALLOWED_HOSTS & Proxy: nil"]
        R2["Custom DialContext DNS & Blocked IP Filter<br/>Block Loopback, Private, Link-Local,<br/>CGNAT, NAT64, 6to4, Teredo,<br/>Zoned IPv6 & reserved ranges"]
        R3["Direct Validated IP Dial<br/>Connect directly to validated IP<br/>Mitigates DNS rebinding"]
        R4["Redirect Re-validation & Header Strip<br/>Max 10 hops, allowlist re-check<br/>Block HTTPS-to-HTTP downgrade<br/>Strip cross-origin auth & cookies"]
        R5["io.LimitReader Cap & Single GET Retry<br/>Cap body up to 10 MiB<br/>1 GET retry on network or 502/503/504"]
        REST_ERR["Block Request<br/>Error; warn-log SSRF/redirects"]

        REST_IN --> R1
        R1 -->|"Allowed"| R2
        R1 -->|"Denied"| REST_ERR
        R2 -->|"Public IPs Only"| R3
        R2 -->|"Blocked IP"| REST_ERR
        R3 --> R4
        R4 -->|"Allowed"| R5
        R4 -->|"Blocked"| REST_ERR
    end
```

### Security Controls

1. **Authentication & Transport Hygiene**
   - HTTP mode binds exclusively to loopback (`127.0.0.1:8080`) by default to prevent accidental LAN or public exposure; container and public deployments should explicitly set `MCP_ADDR=:8080` and configure `MCP_AUTH_TOKEN`.
   - `/mcp` Bearer validation matches the RFC 9110 case-insensitive `Bearer` scheme, compares SHA-256 digests with `crypto/subtle.ConstantTimeCompare` (eliminating both value and length timing side channels), and rejects duplicate `Authorization` headers.
   - `GET /healthz` stays unauthenticated for Kubernetes/Docker probes while exposing only non-sensitive liveness metadata.
   - `ReadHeaderTimeout` (10s) and `IdleTimeout` (120s) mitigate slowloris/idle-socket exhaustion while keeping `WriteTimeout` unset so long-lived SSE streams are not terminated prematurely; `RegisterOnShutdown` closes active MCP sessions so stateful SSE streams exit cleanly during graceful shutdown.
2. **Panic Safety & Secret-Free Observability**
   - All logs are JSON-formatted via `log/slog` and written exclusively to `stderr` so Stdio JSON-RPC frames on `stdout` are never corrupted.
   - `RequestLoggingMiddleware` never logs request headers (`Authorization`, `Cookie`, `X-API-Key`), query parameters, or bodies.
   - HTTP `RecoveryMiddleware` logs full stack traces only to `stderr` and returns a generic `{"error":"internal server error"}` HTTP 500 payload to clients.
   - MCP receiving middleware (`AddReceivingMiddleware`) wraps every MCP request and tool handler in both Stdio and Streamable HTTP modes, logging panics with `method` and stack trace to `stderr` and returning a sanitized JSON-RPC `-32603` internal error without crashing the process or leaking stack traces.
3. **PostgreSQL Read-Only Defense-in-Depth (`query_postgres`)**
   - **Layer 1 — DSN Protocol & Lexical SQL Validator**: Rejects `default_query_exec_mode=simple_protocol` and disabled `standard_conforming_strings` in the DSN (keeping PostgreSQL's extended protocol single-statement enforcement intact); strips `--` line comments and nested `/* ... */` block comments while respecting `'...'`, `E'...'`, `$$...$$` / `$tag$...$tag$` dollar-quoted literals (aligned with PostgreSQL's lexer), and `"..."` identifiers; rejects NUL bytes, Unicode-escaped identifiers (`U&"..."`), multi-statement semicolon chaining, row-locking clauses (`FOR SHARE`/`FOR KEY SHARE`), and dangerous server/admin/dynamic-SQL functions (`pg_read_file`, `lo_*`, `dblink*`, `pg_terminate_backend`, `query_to_xml*`, `set_config`, advisory locks); allows only `SELECT`, `WITH ... SELECT`, or `EXPLAIN SELECT/WITH`; blocks write/DDL/DCL keywords (`INSERT`, `UPDATE`, `DELETE`, `DROP`, `ALTER`, `CREATE`, `TRUNCATE`, `GRANT`, `REVOKE`, `COPY`, `CALL`, `DO`, `MERGE`, `INTO`) anywhere in the statement, including writable CTEs.
   - **Layer 2 — Read-Only Transaction**: Executes every query inside `sql.TxOptions{ReadOnly: true}` and rolls back on completion using a separate transaction context so early query cancellation on truncation never aborts `tx.Rollback()`.
   - **Layer 3 — Resource Caps**: Enforces `context.WithTimeout` (`MCP_PG_QUERY_TIMEOUT`), SQL length cap (`64 KiB`), scanned row cap (`MCP_PG_MAX_ROWS`), and total serialized result byte cap (`MCP_PG_MAX_RESULT_BYTES`, default 4 MiB, up to 16 MiB) to prevent single-column OOM.
   - **Layer 4 — Database Role Isolation**: The included `examples/init.sql` provisions a dedicated `mcp_readonly` role with `SELECT`-only privileges.
4. **Anti-SSRF Protection (`call_rest_api`)**
   - Accepts only `http` and `https` schemes without URL userinfo and strictly enforces `MCP_ALLOWED_HOSTS` (and forbids `Host`, `Content-Length`, `Transfer-Encoding`, and malformed header overrides).
   - Disables environment HTTP proxies (`Proxy: nil`) so proxy settings cannot bypass SSRF checks.
   - Custom `DialContext` resolves DNS, rejects loopback, RFC1918 private, link-local (`169.254.0.0/16` cloud metadata), CGNAT (`100.64.0.0/10`), NAT64 (`64:ff9b::/96`, `64:ff9b:1::/48`), 6to4 (`2002::/16`), Teredo (`2001::/23`), IPv4-mapped/translated IPv6, zoned IPv6, multicast, unspecified, documentation/benchmarking, and reserved ranges, and dials the validated IP directly to mitigate DNS rebinding.
   - Re-validates every HTTP redirect target against the scheme and host allowlist (capped at 10 redirects), blocks `https` → `http` downgrades, and strips sensitive headers (`Authorization`, `Proxy-Authorization`, `Cookie`, `X-API-Key`, etc.) across origin changes.
   - Caps response reads via `io.LimitReader` (`MCP_HTTP_MAX_BODY_BYTES`, up to 10 MiB) to prevent OOM and retries `GET` requests at most once on transient network errors or `502`/`503`/`504`.
5. **Hardened Container Runtime**
   - Multi-stage `Dockerfile` builds a static `CGO_ENABLED=0` binary (`-trimpath -ldflags="-s -w"`) and runs it on `alpine:3.21` under a dedicated non-root user (`10001:10001`).
   - `docker-compose.yml` further applies `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, and `stop_grace_period: 15s`, binding the demo port to `127.0.0.1`.

---

## Local Development & Testing

### Prerequisites

- Go **1.26+** (or Go 1.24+ if adjusting `go.mod`)
- Docker & Docker Compose *(optional, for containerized demo)*

### Common Commands (`Makefile`)

```bash
make help          # List all available targets
make vet           # Run go vet ./...
make test          # Run go test -v -race ./...
make build         # Build binary to bin/go-mcp-starter
make run-stdio     # Run locally in Stdio mode
make run-http      # Run locally in Streamable HTTP mode (127.0.0.1:8080)
make docker-build  # Build the production multi-stage Docker image
make up            # Start PostgreSQL + HTTP MCP server via Docker Compose
make down          # Stop Docker Compose stack
make clean         # Remove bin/ build artifacts
```

### Direct Go Commands

```bash
go vet ./...
go test -v -race ./...
go build -o bin/go-mcp-starter ./cmd/server
```

All unit and end-to-end tests run completely offline without requiring a live PostgreSQL instance or external network access.

---

## Project Layout

```text
.
├── cmd/
│   └── server/
│       └── main.go                  # CLI entrypoint, resource lifecycle, signal handling
├── internal/
│   ├── config/
│   │   ├── config.go                # Unified CLI flag & env configuration loader
│   │   └── config_test.go           # Precedence & validation tests
│   ├── server/
│   │   ├── server.go                # MCP server setup & conditional tool registration
│   │   └── server_test.go           # In-memory MCP client/server integration tests
│   ├── tools/
│   │   ├── postgres.go              # Multi-layer read-only PostgreSQL query tool
│   │   ├── postgres_test.go         # SQL guard, ReadOnly tx, truncation & timeout tests
│   │   ├── rest.go                  # Allowlisted anti-SSRF REST API proxy tool
│   │   ├── rest_internal_test.go    # Internal redirect-downgrade & URL-redaction tests
│   │   └── rest_test.go             # Allowlist, SSRF, redirect, cap, retry & timeout tests
│   └── transport/
│       ├── auth.go                  # Constant-time Bearer token middleware
│       ├── auth_test.go             # Auth middleware tests
│       ├── middleware.go            # Panic recovery & secret-safe request logging middleware
│       ├── middleware_test.go       # Panic recovery, log redaction & SSE flusher tests
│       ├── http.go                  # Streamable HTTP handler, /healthz & graceful server
│       └── http_test.go             # HTTP unit & Streamable HTTP E2E tests
├── examples/
│   ├── init.sql                     # Demo customers/orders schema, seed data & mcp_readonly role
│   ├── mcp.http.json                # Copy-paste Cursor / HTTP MCP client config
│   └── mcp.stdio.json               # Copy-paste Cursor / Claude Desktop Stdio config
├── Dockerfile                       # Multi-stage static Go build on non-root Alpine + HEALTHCHECK
├── .dockerignore                    # Minimal Docker build context rules
├── docker-compose.yml               # One-command PostgreSQL + HTTP MCP server demo stack
├── .env.example                     # Documented environment variable template
├── Makefile                         # Build, test, vet & Docker Compose developer workflows
├── README.md
└── README_ZH.md
```
