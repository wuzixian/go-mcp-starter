package server

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wuzixian/go-mcp-starter/internal/tools"
)

const (
	// DefaultServiceName is the default MCP server implementation name.
	DefaultServiceName = "go-mcp-starter"
	// DefaultVersion is the default semantic version advertised during initialization.
	DefaultVersion = "0.1.0"
	// DefaultInstructions provides baseline guidance to connected MCP clients.
	DefaultInstructions = "Starter Go MCP server. Use health_check to verify server liveness and connectivity."
	// HealthCheckToolName is the registered name of the health check tool.
	HealthCheckToolName = "health_check"
)

// Config configures the MCP server instance.
type Config struct {
	Name         string
	Version      string
	Instructions string
	Logger       *slog.Logger
	// Now returns the current time. Defaults to time.Now when nil.
	Now func() time.Time

	// Postgres configures the optional query_postgres tool.
	// When nil or Postgres.DB is nil, query_postgres is not registered.
	Postgres *tools.PostgresConfig

	// RestAPI configures the optional call_rest_api tool.
	// When nil or RestAPI.AllowedHosts is empty, call_rest_api is not registered.
	RestAPI *tools.RestConfig
}

// Server wraps the underlying MCP server with application configuration and tool registrations.
type Server struct {
	cfg      Config
	mcp      *mcp.Server
	restTool *tools.RestTool
}

// HealthCheckInput defines the input arguments for the health_check tool.
type HealthCheckInput struct {
	Echo string `json:"echo,omitempty" jsonschema:"Optional message to echo back in the response"`
}

// HealthCheckOutput defines the structured response returned by the health_check tool.
type HealthCheckOutput struct {
	Status    string `json:"status" jsonschema:"Current server health status"`
	Service   string `json:"service" jsonschema:"MCP server service name"`
	Version   string `json:"version" jsonschema:"MCP server version"`
	Timestamp string `json:"timestamp" jsonschema:"Server UTC timestamp in RFC3339 format"`
	Echo      string `json:"echo" jsonschema:"Echoed message from the input, or empty string if omitted"`
}

// New constructs a configured MCP server and registers all enabled tools.
func New(cfg Config) *Server {
	if cfg.Name == "" {
		cfg.Name = DefaultServiceName
	}
	if cfg.Version == "" {
		cfg.Version = DefaultVersion
	}
	if cfg.Instructions == "" {
		cfg.Instructions = DefaultInstructions
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	mcpServer := mcp.NewServer(
		&mcp.Implementation{
			Name:    cfg.Name,
			Version: cfg.Version,
		},
		&mcp.ServerOptions{
			Instructions: cfg.Instructions,
			Logger:       cfg.Logger,
		},
	)
	mcpServer.AddReceivingMiddleware(panicRecoveryMiddleware(cfg.Logger))

	s := &Server{
		cfg: cfg,
		mcp: mcpServer,
	}
	s.registerTools()
	return s
}

// panicRecoveryMiddleware catches panics from any MCP request or tool handler,
// logs the method, panic value, and stack trace to stderr via slog, and returns
// a generic JSON-RPC internal error without leaking internal details to clients.
// Registering it on the MCP server protects both Stdio and Streamable HTTP modes.
func panicRecoveryMiddleware(logger *slog.Logger) mcp.Middleware {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (res mcp.Result, err error) {
			defer func() {
				if rec := recover(); rec != nil {
					logger.ErrorContext(ctx, "panic recovered in MCP handler",
						slog.String("method", method),
						slog.String("panic", fmt.Sprint(rec)),
						slog.String("stack", string(debug.Stack())),
					)
					res = nil
					err = &jsonrpc.Error{
						Code:    jsonrpc.CodeInternalError,
						Message: "internal server error",
					}
				}
			}()

			return next(ctx, method, req)
		}
	}
}

// MCPServer returns the underlying SDK server so transports (Stdio, Streamable HTTP, SSE)
// can attach to it directly.
func (s *Server) MCPServer() *mcp.Server {
	return s.mcp
}

// Run serves MCP requests over the provided transport until the client disconnects
// or ctx is canceled.
func (s *Server) Run(ctx context.Context, transport mcp.Transport) error {
	return s.mcp.Run(ctx, transport)
}

// Close releases background resources owned by registered tools (such as idle HTTP connections).
func (s *Server) Close() {
	if s.restTool != nil {
		s.restTool.Close()
	}
}

func (s *Server) registerTools() {
	destructive := false
	openWorld := false

	mcp.AddTool(
		s.mcp,
		&mcp.Tool{
			Name:        HealthCheckToolName,
			Title:       "Health Check",
			Description: "Returns the server health status, metadata, UTC timestamp, and an optional echoed message.",
			Annotations: &mcp.ToolAnnotations{
				Title:           "Health Check",
				ReadOnlyHint:    true,
				IdempotentHint:  true,
				DestructiveHint: &destructive,
				OpenWorldHint:   &openWorld,
			},
		},
		s.handleHealthCheck,
	)

	if s.cfg.Postgres != nil && s.cfg.Postgres.DB != nil {
		pgCfg := *s.cfg.Postgres
		if pgCfg.Logger == nil {
			pgCfg.Logger = s.cfg.Logger
		}
		pgTool := tools.RegisterPostgresTool(s.mcp, pgCfg)
		effective := pgTool.Config()
		s.cfg.Logger.Info("registered MCP tool",
			slog.String("tool", tools.QueryPostgresToolName),
			slog.Int("max_rows", effective.MaxRows),
			slog.Int64("max_result_bytes", effective.MaxResultBytes),
			slog.Duration("query_timeout", effective.QueryTimeout),
		)
	}

	if s.cfg.RestAPI != nil && len(s.cfg.RestAPI.AllowedHosts) > 0 {
		restCfg := *s.cfg.RestAPI
		if restCfg.Logger == nil {
			restCfg.Logger = s.cfg.Logger
		}
		s.restTool = tools.RegisterRestTool(s.mcp, restCfg)
		effective := s.restTool.Config()
		s.cfg.Logger.Info("registered MCP tool",
			slog.String("tool", tools.CallRESTAPIToolName),
			slog.Int("allowed_hosts_count", len(effective.AllowedHosts)),
			slog.Duration("timeout", effective.Timeout),
			slog.Int64("max_body_bytes", effective.MaxBodyBytes),
		)
	}
}

func (s *Server) handleHealthCheck(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input HealthCheckInput,
) (*mcp.CallToolResult, HealthCheckOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, HealthCheckOutput{}, err
	}

	out := HealthCheckOutput{
		Status:    "ok",
		Service:   s.cfg.Name,
		Version:   s.cfg.Version,
		Timestamp: s.cfg.Now().UTC().Format(time.RFC3339),
		Echo:      input.Echo,
	}

	s.cfg.Logger.DebugContext(ctx, "handled health_check",
		slog.String("tool", HealthCheckToolName),
		slog.Bool("has_echo", input.Echo != ""),
	)

	return nil, out, nil
}
