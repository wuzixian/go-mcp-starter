package transport_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wuzixian/go-mcp-starter/internal/server"
	"github.com/wuzixian/go-mcp-starter/internal/transport"
)

type bearerRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (rt *bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	if rt.token != "" {
		cloned.Header.Set("Authorization", "Bearer "+rt.token)
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cloned)
}

func newTestHTTPClient(base *http.Client, token string) *http.Client {
	return &http.Client{
		Transport: &bearerRoundTripper{
			base:  base.Transport,
			token: token,
		},
		Timeout: 10 * time.Second,
	}
}

func TestHealthzEndpointUnauthenticated(t *testing.T) {
	fixedTime := time.Date(2026, 12, 29, 8, 30, 0, 0, time.UTC)
	srv := server.New(server.Config{
		Name:    "go-mcp-starter",
		Version: "0.2.0",
		Now:     func() time.Time { return fixedTime },
	})

	handler := transport.NewHTTPHandler(srv.MCPServer(), transport.HTTPOptions{
		ServiceName: "go-mcp-starter",
		Version:     "0.2.0",
		AuthToken:   "secret-token",
		Stateless:   true,
		Now:         func() time.Time { return fixedTime },
	})

	t.Run("GET /healthz succeeds without auth header", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, transport.HealthzPath, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}

		var got transport.HealthzResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal /healthz response: %v", err)
		}
		if got.Status != "ok" {
			t.Errorf("status = %q, want %q", got.Status, "ok")
		}
		if got.Service != "go-mcp-starter" {
			t.Errorf("service = %q, want %q", got.Service, "go-mcp-starter")
		}
		if got.Version != "0.2.0" {
			t.Errorf("version = %q, want %q", got.Version, "0.2.0")
		}
		if got.Timestamp != fixedTime.Format(time.RFC3339) {
			t.Errorf("timestamp = %q, want %q", got.Timestamp, fixedTime.Format(time.RFC3339))
		}
	})

	t.Run("POST /healthz returns 405 Method Not Allowed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, transport.HealthzPath, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
		}
	})
}

func TestNoAuthTokenLogsWarning(t *testing.T) {
	srv := server.New(server.Config{})

	t.Run("warns when AuthToken is empty", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

		_ = transport.NewHTTPHandler(srv.MCPServer(), transport.HTTPOptions{
			Stateless: true,
			Logger:    logger,
		})

		output := buf.String()
		if !strings.Contains(output, `"level":"WARN"`) || !strings.Contains(output, "MCP_AUTH_TOKEN") {
			t.Fatalf("expected warning log mentioning MCP_AUTH_TOKEN, got: %s", output)
		}
	})

	t.Run("does not warn when AuthToken is configured", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

		_ = transport.NewHTTPHandler(srv.MCPServer(), transport.HTTPOptions{
			AuthToken: "configured-token",
			Stateless: true,
			Logger:    logger,
		})

		if buf.Len() != 0 {
			t.Fatalf("expected no warning logs when auth token is set, got: %s", buf.String())
		}
	})
}

func TestNewHTTPServerTimeouts(t *testing.T) {
	srv := server.New(server.Config{})
	httpSrv := transport.NewHTTPServer(srv.MCPServer(), transport.HTTPOptions{
		Addr:      ":8080",
		AuthToken: "token",
		Stateless: true,
	})

	if httpSrv.ReadHeaderTimeout != transport.DefaultReadHeaderTimeout {
		t.Errorf("ReadHeaderTimeout = %v, want %v", httpSrv.ReadHeaderTimeout, transport.DefaultReadHeaderTimeout)
	}
	if httpSrv.IdleTimeout != transport.DefaultIdleTimeout {
		t.Errorf("IdleTimeout = %v, want %v", httpSrv.IdleTimeout, transport.DefaultIdleTimeout)
	}
	if httpSrv.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %v, want 0 (unbounded for SSE streaming)", httpSrv.WriteTimeout)
	}
}

func TestServeHTTPOnListenerGracefulShutdown(t *testing.T) {
	srv := server.New(server.Config{
		Name:    "go-mcp-starter",
		Version: "0.2.0",
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	addr := ln.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- transport.ServeHTTPOnListener(ctx, ln, srv.MCPServer(), transport.HTTPOptions{
			ServiceName:     "go-mcp-starter",
			Version:         "0.2.0",
			AuthToken:       "shutdown-test-token",
			Stateless:       true,
			ShutdownTimeout: 3 * time.Second,
		})
	}()

	// Verify the server is serving requests on /healthz.
	resp, err := http.Get("http://" + addr + transport.HealthzPath)
	if err != nil {
		cancel()
		t.Fatalf("GET /healthz failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("GET /healthz status = %d, want 200", resp.StatusCode)
	}

	// Trigger graceful shutdown.
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeHTTPOnListener returned error on graceful shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeHTTPOnListener did not shut down in time")
	}
}

func TestStreamableHTTPEndToEndWithAuth(t *testing.T) {
	const authToken = "e2e-bearer-token-2026"
	fixedTime := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	srv := server.New(server.Config{
		Name:    "go-mcp-starter",
		Version: "0.2.0",
		Now:     func() time.Time { return fixedTime },
	})

	handler := transport.NewHTTPHandler(srv.MCPServer(), transport.HTTPOptions{
		ServiceName: "go-mcp-starter",
		Version:     "0.2.0",
		AuthToken:   authToken,
		Stateless:   true,
		Now:         func() time.Time { return fixedTime },
	})

	ts := httptest.NewServer(handler)
	defer ts.Close()

	endpoint := ts.URL + transport.MCPPath

	t.Run("authorized client completes initialize, tools/list, and tools/call health_check", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		client := mcp.NewClient(&mcp.Implementation{
			Name:    "e2e-http-client",
			Version: "0.1.0",
		}, nil)

		clientTransport := &mcp.StreamableClientTransport{
			Endpoint:   endpoint,
			HTTPClient: newTestHTTPClient(ts.Client(), authToken),
		}

		session, err := client.Connect(ctx, clientTransport, nil)
		if err != nil {
			t.Fatalf("client.Connect failed: %v", err)
		}
		defer func() { _ = session.Close() }()

		initRes := session.InitializeResult()
		if initRes == nil || initRes.ServerInfo == nil {
			t.Fatalf("unexpected InitializeResult: %#v", initRes)
		}
		if initRes.ServerInfo.Name != "go-mcp-starter" {
			t.Errorf("ServerInfo.Name = %q, want %q", initRes.ServerInfo.Name, "go-mcp-starter")
		}
		if initRes.ServerInfo.Version != "0.2.0" {
			t.Errorf("ServerInfo.Version = %q, want %q", initRes.ServerInfo.Version, "0.2.0")
		}

		listRes, err := session.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		if len(listRes.Tools) != 1 || listRes.Tools[0].Name != server.HealthCheckToolName {
			t.Fatalf("unexpected tools list: %#v", listRes.Tools)
		}

		callRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      server.HealthCheckToolName,
			Arguments: map[string]any{"echo": "streamable-http-ok"},
		})
		if err != nil {
			t.Fatalf("CallTool failed: %v", err)
		}
		if callRes.IsError {
			t.Fatalf("CallTool returned IsError=true: %#v", callRes.Content)
		}

		rawStructured, err := json.Marshal(callRes.StructuredContent)
		if err != nil {
			t.Fatalf("marshal StructuredContent: %v", err)
		}
		var out server.HealthCheckOutput
		if err := json.Unmarshal(rawStructured, &out); err != nil {
			t.Fatalf("unmarshal StructuredContent: %v", err)
		}

		if out.Status != "ok" {
			t.Errorf("status = %q, want %q", out.Status, "ok")
		}
		if out.Service != "go-mcp-starter" {
			t.Errorf("service = %q, want %q", out.Service, "go-mcp-starter")
		}
		if out.Version != "0.2.0" {
			t.Errorf("version = %q, want %q", out.Version, "0.2.0")
		}
		if out.Timestamp != fixedTime.Format(time.RFC3339) {
			t.Errorf("timestamp = %q, want %q", out.Timestamp, fixedTime.Format(time.RFC3339))
		}
		if out.Echo != "streamable-http-ok" {
			t.Errorf("echo = %q, want %q", out.Echo, "streamable-http-ok")
		}
	})

	t.Run("unauthorized client without token is rejected with 401", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		client := mcp.NewClient(&mcp.Implementation{
			Name:    "unauth-client",
			Version: "0.1.0",
		}, nil)

		clientTransport := &mcp.StreamableClientTransport{
			Endpoint:             endpoint,
			HTTPClient:           ts.Client(),
			DisableStandaloneSSE: true,
			MaxRetries:           -1,
		}

		_, err := client.Connect(ctx, clientTransport, nil)
		if err == nil {
			t.Fatal("expected unauthorized client.Connect to fail, got nil")
		}

		// Also verify exact HTTP 401 and WWW-Authenticate header on /mcp.
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("POST /mcp without token failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
		}
		if got := resp.Header.Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("WWW-Authenticate = %q, want %q", got, "Bearer")
		}
	})

	t.Run("client with wrong token is rejected", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		client := mcp.NewClient(&mcp.Implementation{
			Name:    "wrong-token-client",
			Version: "0.1.0",
		}, nil)

		clientTransport := &mcp.StreamableClientTransport{
			Endpoint:             endpoint,
			HTTPClient:           newTestHTTPClient(ts.Client(), "wrong-token"),
			DisableStandaloneSSE: true,
			MaxRetries:           -1,
		}

		_, err := client.Connect(ctx, clientTransport, nil)
		if err == nil {
			t.Fatal("expected wrong-token client.Connect to fail, got nil")
		}
	})

	t.Run("/healthz remains accessible without token on same server", func(t *testing.T) {
		resp, err := ts.Client().Get(ts.URL + transport.HealthzPath)
		if err != nil {
			t.Fatalf("GET /healthz failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /healthz status = %d, want 200", resp.StatusCode)
		}
	})
}

func TestStreamableHTTPEndToEndNoAuthAndStateful(t *testing.T) {
	srv := server.New(server.Config{
		Name:    "go-mcp-starter",
		Version: "0.2.0",
	})

	handler := transport.NewHTTPHandler(srv.MCPServer(), transport.HTTPOptions{
		ServiceName: "go-mcp-starter",
		Version:     "0.2.0",
		Stateless:   false,
	})

	ts := httptest.NewServer(handler)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := mcp.NewClient(&mcp.Implementation{
		Name:    "dev-client",
		Version: "0.1.0",
	}, nil)

	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + transport.MCPPath,
		HTTPClient: ts.Client(),
	}, nil)
	if err != nil {
		t.Fatalf("client.Connect failed: %v", err)
	}
	defer func() { _ = session.Close() }()

	callRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      server.HealthCheckToolName,
		Arguments: map[string]any{"echo": "stateful-dev"},
	})
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}
	if callRes.IsError {
		t.Fatalf("CallTool returned IsError=true: %#v", callRes.Content)
	}
}

func TestServeHTTPOnListenerNilListenerReturnsError(t *testing.T) {
	srv := server.New(server.Config{})
	err := transport.ServeHTTPOnListener(context.Background(), nil, srv.MCPServer(), transport.HTTPOptions{})
	if err == nil || !strings.Contains(err.Error(), "listener must not be nil") {
		t.Fatalf("expected nil listener error, got: %v", err)
	}
}

func TestServeHTTPOnListenerStatefulSSEShutdown(t *testing.T) {
	srv := server.New(server.Config{
		Name:    "go-mcp-starter",
		Version: "0.2.0",
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	endpoint := "http://" + ln.Addr().String() + transport.MCPPath

	srvCtx, srvCancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- transport.ServeHTTPOnListener(srvCtx, ln, srv.MCPServer(), transport.HTTPOptions{
			ServiceName:     "go-mcp-starter",
			Version:         "0.2.0",
			Stateless:       false,
			ShutdownTimeout: 5 * time.Second,
		})
	}()

	// Establish a stateful MCP session and open a hanging standalone GET SSE stream.
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"sse-test","version":"0.1.0"}}}`
	initReq, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(initBody))
	if err != nil {
		srvCancel()
		t.Fatalf("NewRequest initialize: %v", err)
	}
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")

	httpClient := &http.Client{Timeout: 10 * time.Second}
	initResp, err := httpClient.Do(initReq)
	if err != nil {
		srvCancel()
		t.Fatalf("POST initialize failed: %v", err)
	}
	sessionID := initResp.Header.Get("Mcp-Session-Id")
	_ = initResp.Body.Close()
	if initResp.StatusCode != http.StatusOK || sessionID == "" {
		srvCancel()
		t.Fatalf("initialize status=%d sessionID=%q, want 200 with Mcp-Session-Id", initResp.StatusCode, sessionID)
	}

	sseReq, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		srvCancel()
		t.Fatalf("NewRequest SSE GET: %v", err)
	}
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("Mcp-Session-Id", sessionID)
	sseReq.Header.Set("MCP-Protocol-Version", "2025-11-25")

	sseClient := &http.Client{}
	sseResp, err := sseClient.Do(sseReq)
	if err != nil {
		srvCancel()
		t.Fatalf("GET SSE stream failed: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != http.StatusOK {
		srvCancel()
		t.Fatalf("GET SSE status = %d, want 200", sseResp.StatusCode)
	}

	// Cancel server context while the stateful SSE GET stream is still open.
	// RegisterOnShutdown must close active MCP sessions so Shutdown completes cleanly
	// well before the 5s ShutdownTimeout and returns nil (exit code 0).
	start := time.Now()
	srvCancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeHTTPOnListener returned error on stateful SSE shutdown: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("stateful SSE shutdown took %v, expected prompt termination before 5s ShutdownTimeout", elapsed)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("ServeHTTPOnListener did not shut down in time")
	}
}

func TestStreamableHTTPPanicRecoveryInMCPTool(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{
		Level: slog.LevelError,
	}))

	srv := server.New(server.Config{
		Name:    "go-mcp-starter",
		Version: "0.2.0",
		Logger:  logger,
	})

	type panicInput struct{}
	type panicOutput struct{}
	mcp.AddTool(
		srv.MCPServer(),
		&mcp.Tool{
			Name:        "http_panic_tool",
			Description: "Panics during Streamable HTTP tool invocation.",
		},
		func(_ context.Context, _ *mcp.CallToolRequest, _ panicInput) (*mcp.CallToolResult, panicOutput, error) {
			panic("http tool secret panic: db-cred-xyz")
		},
	)

	handler := transport.NewHTTPHandler(srv.MCPServer(), transport.HTTPOptions{
		AuthToken: "http-panic-token",
		Stateless: true,
		Logger:    logger,
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := mcp.NewClient(&mcp.Implementation{Name: "http-panic-client", Version: "0.1.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + transport.MCPPath,
		HTTPClient: newTestHTTPClient(ts.Client(), "http-panic-token"),
	}, nil)
	if err != nil {
		t.Fatalf("client.Connect failed: %v", err)
	}
	defer func() { _ = session.Close() }()

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "http_panic_tool",
		Arguments: map[string]any{},
	})
	if err == nil {
		t.Fatal("expected JSON-RPC internal error from panicking HTTP tool, got nil")
	}

	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) {
		t.Fatalf("expected *jsonrpc.Error, got %T: %v", err, err)
	}
	if rpcErr.Code != jsonrpc.CodeInternalError {
		t.Fatalf("JSON-RPC code = %d, want %d", rpcErr.Code, jsonrpc.CodeInternalError)
	}
	for _, leaked := range []string{"db-cred-xyz", "http tool secret panic", "goroutine"} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("Streamable HTTP error leaked %q: %v", leaked, err)
		}
	}

	logOut := logBuf.String()
	for _, want := range []string{`"level":"ERROR"`, `"method":"tools/call"`, `"stack"`, "http tool secret panic"} {
		if !strings.Contains(logOut, want) {
			t.Fatalf("expected stderr panic log to contain %q, got:\n%s", want, logOut)
		}
	}
	if strings.Contains(logOut, "http-panic-token") {
		t.Fatalf("stderr panic log leaked Bearer token:\n%s", logOut)
	}

	// Verify server remains healthy after recovering from HTTP tool panic.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      server.HealthCheckToolName,
		Arguments: map[string]any{"echo": "recovered-http"},
	})
	if err != nil || res.IsError {
		t.Fatalf("subsequent health_check failed after HTTP panic: res=%#v err=%v", res, err)
	}
}
