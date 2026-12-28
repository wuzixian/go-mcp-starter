package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wuzixian/go-mcp-starter/internal/server"
)

// version can be overridden at build time via -ldflags "-X main.version=x.y.z".
var version = server.DefaultVersion

func main() {
	// Stdio transport owns stdout for JSON-RPC frames; all logs must go to stderr.
	log.SetOutput(os.Stderr)
	logger := newStderrLogger(os.Getenv("MCP_LOG_LEVEL"))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := server.New(server.Config{
		Name:    server.DefaultServiceName,
		Version: version,
		Logger:  logger,
	})

	logger.Info("starting MCP server",
		slog.String("service", server.DefaultServiceName),
		slog.String("version", version),
		slog.String("transport", "stdio"),
	)

	err := srv.Run(ctx, &mcp.StdioTransport{})
	switch {
	case err == nil, errors.Is(err, context.Canceled), errors.Is(err, mcp.ErrConnectionClosed):
		logger.Info("MCP server stopped cleanly")
	default:
		logger.Error("MCP server exited with error", slog.Any("error", err))
		os.Exit(1)
	}
}

func newStderrLogger(levelEnv string) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(levelEnv)) {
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
