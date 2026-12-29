package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wuzixian/go-mcp-starter/internal/config"
	"github.com/wuzixian/go-mcp-starter/internal/server"
	"github.com/wuzixian/go-mcp-starter/internal/tools"
	"github.com/wuzixian/go-mcp-starter/internal/transport"
)

// version can be overridden at build time via -ldflags "-X main.version=x.y.z".
var version = server.DefaultVersion

func main() {
	os.Exit(run())
}

func run() int {
	// Stdio transport owns stdout for JSON-RPC frames; all logs must go to stderr.
	log.SetOutput(os.Stderr)

	cfg, err := config.LoadFromOS()
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintf(os.Stderr, "configuration error: %v\n", err)
		return 1
	}

	logger := newStderrLogger(cfg.LogLevel)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var pgCfg *tools.PostgresConfig
	if cfg.PostgresEnabled() {
		db, openErr := tools.OpenPostgresDB(cfg.PostgresDSN)
		if openErr != nil {
			logger.Error("failed to initialize PostgreSQL connection pool", slog.Any("error", openErr))
			return 1
		}
		defer func() {
			if closeErr := db.Close(); closeErr != nil {
				logger.Error("failed to close PostgreSQL connection pool", slog.Any("error", closeErr))
			} else {
				logger.Info("PostgreSQL connection pool closed")
			}
		}()

		pgCfg = &tools.PostgresConfig{
			DB:             tools.NewSQLDBAdapter(db),
			MaxRows:        cfg.PGMaxRows,
			MaxResultBytes: cfg.PGMaxResultBytes,
			QueryTimeout:   cfg.PGQueryTimeout,
			Logger:         logger,
		}
	}

	var restCfg *tools.RestConfig
	if cfg.RestAPIEnabled() {
		restCfg = &tools.RestConfig{
			AllowedHosts: cfg.AllowedHosts,
			Timeout:      cfg.HTTPTimeout,
			MaxBodyBytes: cfg.HTTPMaxBodyBytes,
			Logger:       logger,
		}
	}

	srv := server.New(server.Config{
		Name:     server.DefaultServiceName,
		Version:  version,
		Logger:   logger,
		Postgres: pgCfg,
		RestAPI:  restCfg,
	})
	defer srv.Close()

	switch cfg.Transport {
	case config.TransportStdio:
		logger.Info("starting MCP server",
			slog.String("service", server.DefaultServiceName),
			slog.String("version", version),
			slog.String("transport", config.TransportStdio),
		)

		err = srv.Run(ctx, &mcp.StdioTransport{})
		switch {
		case err == nil, errors.Is(err, context.Canceled), errors.Is(err, mcp.ErrConnectionClosed):
			logger.Info("MCP server stopped cleanly")
			return 0
		default:
			logger.Error("MCP server exited with error", slog.Any("error", err))
			return 1
		}

	case config.TransportHTTP:
		err = transport.ServeHTTP(ctx, srv.MCPServer(), transport.HTTPOptions{
			Addr:        cfg.Addr,
			ServiceName: server.DefaultServiceName,
			Version:     version,
			AuthToken:   cfg.AuthToken,
			Stateless:   cfg.Stateless,
			Logger:      logger,
		})
		if err != nil {
			logger.Error("MCP HTTP server exited with error", slog.Any("error", err))
			return 1
		}
		logger.Info("MCP HTTP server stopped cleanly")
		return 0

	default:
		logger.Error("unsupported transport", slog.String("transport", cfg.Transport))
		return 1
	}
}

func newStderrLogger(levelName string) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(levelName)) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}

	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: level,
	}))
}
