# go-mcp-starter

A minimal, production-ready Go [Model Context Protocol (MCP)](https://modelcontextprotocol.io/) server starter built on the official [`github.com/modelcontextprotocol/go-sdk`](https://github.com/modelcontextprotocol/go-sdk).

## Day 1 Capabilities

- **Stdio Transport**: Serves MCP over `stdin`/`stdout` with JSON-RPC framing.
- **Graceful Shutdown**: Handles `SIGINT` and `SIGTERM` via `signal.NotifyContext`.
- **Stderr-Only Structured Logging**: Uses `log/slog` (JSON format) written strictly to `stderr` so `stdout` is never polluted. Configurable via `MCP_LOG_LEVEL` (`debug`, `info`, `warn`, `error`).
- **`health_check` Tool**: Minimal typed tool with inferred JSON input/output schemas and optional `echo` parameter, returning structured `status`, `service`, `version`, `timestamp` (UTC RFC3339), and `echo`.
- **In-Memory Integration Tests**: Full client/server tests covering `initialize`, `tools/list`, `tools/call` (normal & edge cases), and graceful shutdown.

## Project Layout

```text
.
├── cmd/
│   └── server/
│       └── main.go           # Stdio entrypoint, signal handling, stderr logging
└── internal/
    └── server/
        ├── server.go         # MCP server construction, tool registration, handlers
        └── server_test.go    # In-memory client/server integration tests
```

## Prerequisites

- Go 1.24+

## Local Usage

### Run the server (Stdio)

```bash
go run ./cmd/server
```

Enable debug logs on `stderr`:

```bash
MCP_LOG_LEVEL=debug go run ./cmd/server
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

## Example MCP Client Configuration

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
