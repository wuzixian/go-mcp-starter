package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wuzixian/go-mcp-starter/internal/server"
)

const (
	// MCPPath is the HTTP endpoint path serving the Streamable HTTP MCP transport.
	MCPPath = "/mcp"
	// HealthzPath is the unauthenticated HTTP health check endpoint path.
	HealthzPath = "/healthz"

	DefaultReadHeaderTimeout = 10 * time.Second
	DefaultIdleTimeout       = 120 * time.Second
	DefaultShutdownTimeout   = 10 * time.Second
)

// HTTPOptions configures the Streamable HTTP MCP server.
type HTTPOptions struct {
	Addr              string
	ServiceName       string
	Version           string
	AuthToken         string
	Stateless         bool
	Logger            *slog.Logger
	Now               func() time.Time
	ReadHeaderTimeout time.Duration
	IdleTimeout       time.Duration
	ShutdownTimeout   time.Duration
}

// HealthzResponse is the JSON payload returned by GET /healthz.
type HealthzResponse struct {
	Status    string `json:"status"`
	Service   string `json:"service"`
	Version   string `json:"version"`
	Timestamp string `json:"timestamp"`
}

func (o *HTTPOptions) withDefaults() HTTPOptions {
	res := *o
	if res.ServiceName == "" {
		res.ServiceName = server.DefaultServiceName
	}
	if res.Version == "" {
		res.Version = server.DefaultVersion
	}
	if res.Logger == nil {
		res.Logger = slog.New(slog.DiscardHandler)
	}
	if res.Now == nil {
		res.Now = time.Now
	}
	if res.ReadHeaderTimeout <= 0 {
		res.ReadHeaderTimeout = DefaultReadHeaderTimeout
	}
	if res.IdleTimeout <= 0 {
		res.IdleTimeout = DefaultIdleTimeout
	}
	if res.ShutdownTimeout <= 0 {
		res.ShutdownTimeout = DefaultShutdownTimeout
	}
	return res
}

// NewHTTPHandler constructs the HTTP mux mounting the Streamable HTTP MCP handler
// at /mcp (protected by optional Bearer authentication) and an unauthenticated
// health probe at /healthz, wrapped with structured request logging and panic
// recovery middleware.
func NewHTTPHandler(mcpServer *mcp.Server, opts HTTPOptions) http.Handler {
	cfg := opts.withDefaults()

	if cfg.AuthToken == "" {
		cfg.Logger.Warn("HTTP transport running without Bearer authentication; set MCP_AUTH_TOKEN or --auth-token before exposing this server")
	}

	mcpHandler := mcp.NewStreamableHTTPHandler(
		func(_ *http.Request) *mcp.Server {
			return mcpServer
		},
		&mcp.StreamableHTTPOptions{
			Stateless: cfg.Stateless,
			Logger:    cfg.Logger,
		},
	)

	mux := http.NewServeMux()
	mux.Handle(MCPPath, BearerAuthMiddleware(cfg.AuthToken, mcpHandler))
	mux.HandleFunc("GET "+HealthzPath, func(w http.ResponseWriter, _ *http.Request) {
		resp := HealthzResponse{
			Status:    "ok",
			Service:   cfg.ServiceName,
			Version:   cfg.Version,
			Timestamp: cfg.Now().UTC().Format(time.RFC3339),
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	})

	return RequestLoggingMiddleware(cfg.Logger, RecoveryMiddleware(cfg.Logger, mux))
}

// NewHTTPServer builds an *http.Server with safe timeouts, structured error
// logging, and an on-shutdown hook closing active MCP sessions for stateful SSE.
// WriteTimeout stays unset so streaming SSE responses are not cut off early.
func NewHTTPServer(mcpServer *mcp.Server, opts HTTPOptions) *http.Server {
	cfg := opts.withDefaults()

	httpSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           NewHTTPHandler(mcpServer, cfg),
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		ErrorLog:          slog.NewLogLogger(cfg.Logger.Handler(), slog.LevelError),
	}
	if mcpServer != nil {
		// Close active MCP sessions on shutdown so hanging stateful SSE GET
		// requests terminate cleanly instead of blocking until ShutdownTimeout.
		httpSrv.RegisterOnShutdown(func() {
			for session := range mcpServer.Sessions() {
				_ = session.Close()
			}
		})
	}
	return httpSrv
}

// ServeHTTP listens on opts.Addr and serves MCP over Streamable HTTP until ctx is
// canceled, then performs a graceful shutdown bounded by opts.ShutdownTimeout.
func ServeHTTP(ctx context.Context, mcpServer *mcp.Server, opts HTTPOptions) error {
	ln, err := net.Listen("tcp", opts.Addr)
	if err != nil {
		return fmt.Errorf("listen %q: %w", opts.Addr, err)
	}
	return ServeHTTPOnListener(ctx, ln, mcpServer, opts)
}

// ServeHTTPOnListener serves MCP over Streamable HTTP on an existing net.Listener
// until ctx is canceled, then shuts down gracefully.
func ServeHTTPOnListener(ctx context.Context, ln net.Listener, mcpServer *mcp.Server, opts HTTPOptions) error {
	if ln == nil {
		return errors.New("listener must not be nil")
	}

	cfg := opts.withDefaults()
	httpSrv := NewHTTPServer(mcpServer, cfg)

	// Keep request contexts alive during graceful shutdown, then cancel them
	// if shutdown times out so lingering SSE streams exit promptly.
	baseCtx, baseCancel := context.WithCancel(context.Background())
	defer baseCancel()
	httpSrv.BaseContext = func(net.Listener) context.Context {
		return baseCtx
	}

	cfg.Logger.Info("starting MCP HTTP server",
		slog.String("service", cfg.ServiceName),
		slog.String("version", cfg.Version),
		slog.String("transport", "http"),
		slog.String("addr", ln.Addr().String()),
		slog.String("mcp_path", MCPPath),
		slog.String("healthz_path", HealthzPath),
		slog.Bool("stateless", cfg.Stateless),
		slog.Bool("auth_enabled", cfg.AuthToken != ""),
	)

	serveErrCh := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErrCh <- err
	}()

	select {
	case err := <-serveErrCh:
		return err
	case <-ctx.Done():
		cfg.Logger.Info("shutting down MCP HTTP server",
			slog.Duration("timeout", cfg.ShutdownTimeout),
		)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()

		shutdownErr := httpSrv.Shutdown(shutdownCtx)
		if shutdownErr != nil {
			baseCancel()
			_ = httpSrv.Close()
		}
		serveErr := <-serveErrCh
		if shutdownErr != nil {
			return fmt.Errorf("graceful HTTP shutdown failed: %w", shutdownErr)
		}
		return serveErr
	}
}
