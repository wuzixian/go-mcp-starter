package server_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wuzixian/go-mcp-starter/internal/server"
	"github.com/wuzixian/go-mcp-starter/internal/tools"
)

func setupTestSession(t *testing.T, cfg server.Config) (*mcp.ClientSession, context.CancelFunc, <-chan error) {
	t.Helper()
	return connectTestServer(t, server.New(cfg))
}

func connectTestServer(t *testing.T, srv *server.Server) (*mcp.ClientSession, context.CancelFunc, <-chan error) {
	t.Helper()

	clientTransport, serverTransport := mcp.NewInMemoryTransports()

	serverCtx, cancelServer := context.WithCancel(context.Background())
	serverErrCh := make(chan error, 1)
	go func() {
		defer close(serverErrCh)
		serverErrCh <- srv.Run(serverCtx, serverTransport)
	}()

	client := mcp.NewClient(
		&mcp.Implementation{
			Name:    "test-client",
			Version: "0.0.1",
		},
		nil,
	)

	connectCtx, cancelConnect := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelConnect()

	session, err := client.Connect(connectCtx, clientTransport, nil)
	if err != nil {
		cancelServer()
		t.Fatalf("client.Connect failed: %v", err)
	}

	t.Cleanup(func() {
		_ = session.Close()
		cancelServer()
		select {
		case <-serverErrCh:
		case <-time.After(5 * time.Second):
			t.Errorf("server did not shut down in time")
		}
	})

	return session, cancelServer, serverErrCh
}

func TestInitialize(t *testing.T) {
	session, _, _ := setupTestSession(t, server.Config{
		Name:    "go-mcp-starter-test",
		Version: "1.2.3",
	})

	initRes := session.InitializeResult()
	if initRes == nil {
		t.Fatal("expected non-nil InitializeResult")
	}
	if initRes.ServerInfo == nil {
		t.Fatal("expected non-nil ServerInfo")
	}
	if initRes.ServerInfo.Name != "go-mcp-starter-test" {
		t.Fatalf("server name = %q, want %q", initRes.ServerInfo.Name, "go-mcp-starter-test")
	}
	if initRes.ServerInfo.Version != "1.2.3" {
		t.Fatalf("server version = %q, want %q", initRes.ServerInfo.Version, "1.2.3")
	}
	if initRes.Instructions != server.DefaultInstructions {
		t.Fatalf("instructions = %q, want %q", initRes.Instructions, server.DefaultInstructions)
	}
	if initRes.Capabilities == nil || initRes.Capabilities.Tools == nil {
		t.Fatalf("expected tools capability to be advertised, got %#v", initRes.Capabilities)
	}
}

func TestListTools(t *testing.T) {
	session, _, _ := setupTestSession(t, server.Config{})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if len(res.Tools) != 1 {
		t.Fatalf("len(Tools) = %d, want 1", len(res.Tools))
	}

	tool := res.Tools[0]
	if tool.Name != server.HealthCheckToolName {
		t.Fatalf("tool name = %q, want %q", tool.Name, server.HealthCheckToolName)
	}
	if tool.Description == "" {
		t.Fatal("expected non-empty tool description")
	}
	if tool.Annotations == nil {
		t.Fatal("expected tool annotations to be set")
	}
	if !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
		t.Fatalf("expected ReadOnlyHint and IdempotentHint to be true, got %+v", tool.Annotations)
	}
	if tool.InputSchema == nil {
		t.Fatal("expected non-nil InputSchema")
	}
	if tool.OutputSchema == nil {
		t.Fatal("expected non-nil OutputSchema")
	}

	// Verify inferred input schema exposes optional "echo" string property.
	var inputSchema struct {
		Type       string                       `json:"type"`
		Properties map[string]map[string]string `json:"properties"`
		Required   []string                     `json:"required"`
	}
	rawInputSchema, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatalf("marshal InputSchema failed: %v", err)
	}
	if err := json.Unmarshal(rawInputSchema, &inputSchema); err != nil {
		t.Fatalf("unmarshal InputSchema failed: %v", err)
	}
	if inputSchema.Type != "object" {
		t.Fatalf("InputSchema.type = %q, want %q", inputSchema.Type, "object")
	}
	if inputSchema.Properties["echo"]["type"] != "string" {
		t.Fatalf("InputSchema.properties.echo.type = %q, want %q", inputSchema.Properties["echo"]["type"], "string")
	}
	for _, req := range inputSchema.Required {
		if req == "echo" {
			t.Fatal("expected echo to be optional, but found it in InputSchema.required")
		}
	}

	// Verify inferred output schema includes all structured health fields.
	var outputSchema struct {
		Type       string                       `json:"type"`
		Properties map[string]map[string]string `json:"properties"`
	}
	rawOutputSchema, err := json.Marshal(tool.OutputSchema)
	if err != nil {
		t.Fatalf("marshal OutputSchema failed: %v", err)
	}
	if err := json.Unmarshal(rawOutputSchema, &outputSchema); err != nil {
		t.Fatalf("unmarshal OutputSchema failed: %v", err)
	}
	for _, field := range []string{"status", "service", "version", "timestamp", "echo"} {
		if outputSchema.Properties[field]["type"] != "string" {
			t.Fatalf("OutputSchema.properties.%s.type = %q, want %q", field, outputSchema.Properties[field]["type"], "string")
		}
	}
}

func TestCallHealthCheck(t *testing.T) {
	fixedTime := time.Date(2026, 12, 29, 10, 20, 30, 0, time.FixedZone("UTC+8", 8*3600))
	expectedTimestamp := fixedTime.UTC().Format(time.RFC3339)

	session, _, _ := setupTestSession(t, server.Config{
		Name:    "go-mcp-starter",
		Version: "0.1.0",
		Now:     func() time.Time { return fixedTime },
	})

	tests := []struct {
		name     string
		args     any
		wantEcho string
	}{
		{
			name:     "with echo message",
			args:     map[string]any{"echo": "hello mcp"},
			wantEcho: "hello mcp",
		},
		{
			name:     "without arguments (nil)",
			args:     nil,
			wantEcho: "",
		},
		{
			name:     "with empty object",
			args:     map[string]any{},
			wantEcho: "",
		},
		{
			name:     "with empty echo string",
			args:     map[string]any{"echo": ""},
			wantEcho: "",
		},
		{
			name:     "with unicode and whitespace",
			args:     map[string]any{"echo": "  你好 MCP  "},
			wantEcho: "  你好 MCP  ",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			res, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      server.HealthCheckToolName,
				Arguments: tc.args,
			})
			if err != nil {
				t.Fatalf("CallTool failed: %v", err)
			}
			if res.IsError {
				t.Fatalf("expected IsError=false, got true with content=%#v", res.Content)
			}

			// Verify structured content.
			rawStructured, err := json.Marshal(res.StructuredContent)
			if err != nil {
				t.Fatalf("marshal StructuredContent failed: %v", err)
			}
			var gotStructured server.HealthCheckOutput
			if err := json.Unmarshal(rawStructured, &gotStructured); err != nil {
				t.Fatalf("unmarshal StructuredContent failed: %v", err)
			}
			assertHealthOutput(t, gotStructured, "go-mcp-starter", "0.1.0", expectedTimestamp, tc.wantEcho)

			// Verify fallback JSON text content populated by SDK.
			if len(res.Content) == 0 {
				t.Fatal("expected non-empty Content")
			}
			textContent, ok := res.Content[0].(*mcp.TextContent)
			if !ok {
				t.Fatalf("expected *mcp.TextContent, got %T", res.Content[0])
			}
			var gotText server.HealthCheckOutput
			if err := json.Unmarshal([]byte(textContent.Text), &gotText); err != nil {
				t.Fatalf("unmarshal TextContent failed: %v", err)
			}
			assertHealthOutput(t, gotText, "go-mcp-starter", "0.1.0", expectedTimestamp, tc.wantEcho)
		})
	}
}

func TestCallHealthCheckEdgeErrors(t *testing.T) {
	session, _, _ := setupTestSession(t, server.Config{})

	t.Run("invalid echo argument type rejected by schema validation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      server.HealthCheckToolName,
			Arguments: map[string]any{"echo": 12345},
		})
		if err != nil {
			t.Fatalf("expected tool-level validation error in CallToolResult, got protocol error: %v", err)
		}
		if !res.IsError {
			t.Fatalf("expected res.IsError=true for non-string echo, got false (content=%#v)", res.Content)
		}
		if len(res.Content) == 0 {
			t.Fatal("expected non-empty error content in CallToolResult")
		}
		textContent, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("expected *mcp.TextContent error payload, got %T", res.Content[0])
		}
		if !strings.Contains(textContent.Text, "validating") {
			t.Fatalf("expected validation error message in content, got %q", textContent.Text)
		}
	})

	t.Run("unknown tool returns error", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "does_not_exist",
		})
		if err == nil {
			t.Fatal("expected error for unknown tool, got nil")
		}
	})
}

func TestGracefulShutdownOnContextCancel(t *testing.T) {
	_, cancelServer, serverErrCh := setupTestSession(t, server.Config{})

	cancelServer()

	select {
	case err := <-serverErrCh:
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, mcp.ErrConnectionClosed) {
			t.Fatalf("unexpected server exit error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not exit after context cancellation")
	}
}

type fakePGDB struct{}
type fakePGTx struct{}
type fakePGRows struct{ idx int }

func (fakePGDB) BeginTx(_ context.Context, opts *sql.TxOptions) (tools.SQLReadOnlyTx, error) {
	if opts == nil || !opts.ReadOnly {
		return nil, errors.New("expected read-only transaction")
	}
	return fakePGTx{}, nil
}

func (fakePGTx) QueryContext(_ context.Context, _ string, _ ...any) (tools.SQLRows, error) {
	return &fakePGRows{}, nil
}

func (fakePGTx) Rollback() error { return nil }

func (r *fakePGRows) Columns() ([]string, error) { return []string{"id", "status"}, nil }
func (r *fakePGRows) Next() bool {
	if r.idx > 0 {
		return false
	}
	r.idx++
	return true
}
func (r *fakePGRows) Scan(dest ...any) error {
	*(dest[0].(*any)) = int64(7)
	*(dest[1].(*any)) = "active"
	return nil
}
func (r *fakePGRows) Err() error   { return nil }
func (r *fakePGRows) Close() error { return nil }

func TestServerRegistersAndCallsOptionalTools(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()

	parsedURL, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}

	session, _, _ := setupTestSession(t, server.Config{
		Postgres: &tools.PostgresConfig{
			DB:           fakePGDB{},
			MaxRows:      10,
			QueryTimeout: 2 * time.Second,
		},
		RestAPI: &tools.RestConfig{
			AllowedHosts:    []string{parsedURL.Host},
			Timeout:         2 * time.Second,
			MaxBodyBytes:    1024,
			AllowPrivateIPs: true,
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	listRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	names := make(map[string]bool, len(listRes.Tools))
	for _, tool := range listRes.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{server.HealthCheckToolName, tools.QueryPostgresToolName, tools.CallRESTAPIToolName} {
		if !names[want] {
			t.Fatalf("expected tool %q to be registered; got %v", want, names)
		}
	}

	t.Run("query_postgres succeeds on valid SELECT", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      tools.QueryPostgresToolName,
			Arguments: map[string]any{"sql": "SELECT id, status FROM jobs"},
		})
		if err != nil {
			t.Fatalf("CallTool query_postgres failed: %v", err)
		}
		if res.IsError {
			t.Fatalf("expected IsError=false, got true: %#v", res.Content)
		}
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatalf("marshal StructuredContent: %v", err)
		}
		var out tools.QueryPostgresOutput
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal QueryPostgresOutput: %v", err)
		}
		if out.RowCount != 1 || out.Truncated || len(out.Columns) != 2 {
			t.Fatalf("unexpected QueryPostgresOutput: %+v", out)
		}
	})

	t.Run("query_postgres returns tool error on blocked write query", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      tools.QueryPostgresToolName,
			Arguments: map[string]any{"sql": "DELETE FROM jobs"},
		})
		if err != nil {
			t.Fatalf("CallTool protocol error: %v", err)
		}
		if !res.IsError {
			t.Fatal("expected IsError=true for blocked DELETE query")
		}
	})

	t.Run("call_rest_api succeeds on allowlisted host", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      tools.CallRESTAPIToolName,
			Arguments: map[string]any{"url": ts.URL + "/ping"},
		})
		if err != nil {
			t.Fatalf("CallTool call_rest_api failed: %v", err)
		}
		if res.IsError {
			t.Fatalf("expected IsError=false, got true: %#v", res.Content)
		}
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatalf("marshal StructuredContent: %v", err)
		}
		var out tools.CallRESTAPIOutput
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal CallRESTAPIOutput: %v", err)
		}
		if out.StatusCode != http.StatusOK || out.Body != `{"ok":true}` {
			t.Fatalf("unexpected CallRESTAPIOutput: %+v", out)
		}
	})

	t.Run("call_rest_api returns tool error on non-allowlisted host", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      tools.CallRESTAPIToolName,
			Arguments: map[string]any{"url": "https://blocked.example.com/data"},
		})
		if err != nil {
			t.Fatalf("CallTool protocol error: %v", err)
		}
		if !res.IsError {
			t.Fatal("expected IsError=true for disallowed host")
		}
	})
}

func TestMCPPanicRecoveryMiddleware(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{
		Level: slog.LevelError,
	}))

	srv := server.New(server.Config{
		Name:    "go-mcp-starter-test",
		Version: "0.1.0",
		Logger:  logger,
	})

	type panicInput struct{}
	type panicOutput struct{}
	mcp.AddTool(
		srv.MCPServer(),
		&mcp.Tool{
			Name:        "panic_tool",
			Description: "Test tool that deliberately panics.",
		},
		func(_ context.Context, _ *mcp.CallToolRequest, _ panicInput) (*mcp.CallToolResult, panicOutput, error) {
			panic("sensitive internal boom: secret-db-password")
		},
	)

	session, _, _ := connectTestServer(t, srv)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Calling the panicking tool must not crash the server and must return a sanitized JSON-RPC internal error.
	_, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "panic_tool",
		Arguments: map[string]any{},
	})
	if err == nil {
		t.Fatal("expected error from panicking tool, got nil")
	}

	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) {
		t.Fatalf("expected *jsonrpc.Error, got %T: %v", err, err)
	}
	if rpcErr.Code != jsonrpc.CodeInternalError {
		t.Fatalf("JSON-RPC error code = %d, want %d", rpcErr.Code, jsonrpc.CodeInternalError)
	}
	for _, leaked := range []string{"sensitive internal boom", "secret-db-password", "goroutine"} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("client error leaked internal detail %q: %v", leaked, err)
		}
	}

	logOutput := logBuf.String()
	for _, want := range []string{`"level":"ERROR"`, `"method":"tools/call"`, `"stack"`, "sensitive internal boom"} {
		if !strings.Contains(logOutput, want) {
			t.Fatalf("expected panic log to contain %q, got:\n%s", want, logOutput)
		}
	}

	// 2. Subsequent normal tool calls on the same server/session must still succeed.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      server.HealthCheckToolName,
		Arguments: map[string]any{"echo": "still alive"},
	})
	if err != nil {
		t.Fatalf("subsequent health_check failed after panic: %v", err)
	}
	if res.IsError {
		t.Fatalf("expected health_check IsError=false after panic, got true: %#v", res.Content)
	}

	rawStructured, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal health_check StructuredContent: %v", err)
	}
	var got server.HealthCheckOutput
	if err := json.Unmarshal(rawStructured, &got); err != nil {
		t.Fatalf("unmarshal health_check output: %v", err)
	}
	if got.Status != "ok" || got.Echo != "still alive" {
		t.Fatalf("unexpected health_check output after panic: %+v", got)
	}
}

func assertHealthOutput(t *testing.T, got server.HealthCheckOutput, wantService, wantVersion, wantTimestamp, wantEcho string) {
	t.Helper()
	if got.Status != "ok" {
		t.Errorf("status = %q, want %q", got.Status, "ok")
	}
	if got.Service != wantService {
		t.Errorf("service = %q, want %q", got.Service, wantService)
	}
	if got.Version != wantVersion {
		t.Errorf("version = %q, want %q", got.Version, wantVersion)
	}
	if got.Timestamp != wantTimestamp {
		t.Errorf("timestamp = %q, want %q", got.Timestamp, wantTimestamp)
	}
	if got.Echo != wantEcho {
		t.Errorf("echo = %q, want %q", got.Echo, wantEcho)
	}
}
