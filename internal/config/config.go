package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// TransportStdio serves MCP over stdin/stdout JSON-RPC framing.
	TransportStdio = "stdio"
	// TransportHTTP serves MCP over the Streamable HTTP transport.
	TransportHTTP = "http"

	DefaultTransport        = TransportStdio
	DefaultAddr             = "127.0.0.1:8080"
	DefaultStateless        = true
	DefaultLogLevel         = "info"
	DefaultPGMaxRows        = 100
	MaxPGMaxRows            = 1000
	DefaultPGMaxResultBytes = int64(4 << 20)  // 4 MiB (4194304 bytes)
	MaxPGMaxResultBytes     = int64(16 << 20) // 16 MiB (16777216 bytes)
	DefaultPGQueryTimeout   = 5 * time.Second
	DefaultHTTPTimeout      = 10 * time.Second
	DefaultHTTPMaxBodyBytes = int64(1 << 20)  // 1 MiB (1048576 bytes)
	MaxHTTPMaxBodyBytes     = int64(10 << 20) // 10 MiB (10485760 bytes)

	EnvTransport        = "MCP_TRANSPORT"
	EnvAddr             = "MCP_ADDR"
	EnvAuthToken        = "MCP_AUTH_TOKEN"
	EnvStateless        = "MCP_STATELESS"
	EnvLogLevel         = "MCP_LOG_LEVEL"
	EnvPostgresDSN      = "MCP_POSTGRES_DSN"
	EnvPGMaxRows        = "MCP_PG_MAX_ROWS"
	EnvPGMaxResultBytes = "MCP_PG_MAX_RESULT_BYTES"
	EnvPGQueryTimeout   = "MCP_PG_QUERY_TIMEOUT"
	EnvAllowedHosts     = "MCP_ALLOWED_HOSTS"
	EnvHTTPTimeout      = "MCP_HTTP_TIMEOUT"
	EnvHTTPMaxBodyBytes = "MCP_HTTP_MAX_BODY_BYTES"
)

// Config holds runtime configuration for the MCP server.
type Config struct {
	Transport string
	Addr      string
	AuthToken string
	Stateless bool
	LogLevel  string

	PostgresDSN      string
	PGMaxRows        int
	PGMaxResultBytes int64
	PGQueryTimeout   time.Duration

	AllowedHosts     []string
	HTTPTimeout      time.Duration
	HTTPMaxBodyBytes int64
}

// AuthEnabled reports whether Bearer authentication is configured.
func (c Config) AuthEnabled() bool {
	return c.AuthToken != ""
}

// PostgresEnabled reports whether the read-only PostgreSQL query tool should be registered.
func (c Config) PostgresEnabled() bool {
	return c.PostgresDSN != ""
}

// RestAPIEnabled reports whether the allowlisted REST API proxy tool should be registered.
func (c Config) RestAPIEnabled() bool {
	return len(c.AllowedHosts) > 0
}

// LogValue implements slog.LogValuer so sensitive fields (AuthToken, PostgresDSN)
// are always redacted if Config is logged.
func (c Config) LogValue() slog.Value {
	redact := func(s string) string {
		if s == "" {
			return ""
		}
		return "[REDACTED]"
	}
	return slog.GroupValue(
		slog.String("transport", c.Transport),
		slog.String("addr", c.Addr),
		slog.String("auth_token", redact(c.AuthToken)),
		slog.Bool("stateless", c.Stateless),
		slog.String("log_level", c.LogLevel),
		slog.String("postgres_dsn", redact(c.PostgresDSN)),
		slog.Int("pg_max_rows", c.PGMaxRows),
		slog.Int64("pg_max_result_bytes", c.PGMaxResultBytes),
		slog.Duration("pg_query_timeout", c.PGQueryTimeout),
		slog.Int("allowed_hosts_count", len(c.AllowedHosts)),
		slog.Duration("http_timeout", c.HTTPTimeout),
		slog.Int64("http_max_body_bytes", c.HTTPMaxBodyBytes),
	)
}

// LoadFromOS loads configuration from os.Args[1:] and process environment variables,
// writing flag usage/error output strictly to os.Stderr.
func LoadFromOS() (Config, error) {
	return Load(os.Args[1:], os.Getenv, os.Stderr)
}

// Load parses configuration from CLI flags and environment variables.
// Precedence order is: CLI flags > environment variables > built-in defaults.
func Load(args []string, getenv func(string) string, output io.Writer) (Config, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if output == nil {
		output = io.Discard
	}

	cfg := Config{
		Transport:        DefaultTransport,
		Addr:             DefaultAddr,
		Stateless:        DefaultStateless,
		LogLevel:         DefaultLogLevel,
		PGMaxRows:        DefaultPGMaxRows,
		PGMaxResultBytes: DefaultPGMaxResultBytes,
		PGQueryTimeout:   DefaultPGQueryTimeout,
		HTTPTimeout:      DefaultHTTPTimeout,
		HTTPMaxBodyBytes: DefaultHTTPMaxBodyBytes,
	}

	var allowedHostsRaw string

	fs := flag.NewFlagSet("go-mcp-starter", flag.ContinueOnError)
	fs.SetOutput(output)

	fs.StringVar(&cfg.Transport, "transport", DefaultTransport,
		fmt.Sprintf("Transport mode: %s or %s (env: %s)", TransportStdio, TransportHTTP, EnvTransport))
	fs.StringVar(&cfg.Addr, "addr", DefaultAddr,
		fmt.Sprintf("HTTP listen address (env: %s)", EnvAddr))
	fs.StringVar(&cfg.AuthToken, "auth-token", "",
		fmt.Sprintf("Optional Bearer token for HTTP /mcp authentication (env: %s)", EnvAuthToken))
	fs.BoolVar(&cfg.Stateless, "stateless", DefaultStateless,
		fmt.Sprintf("Enable stateless Streamable HTTP mode for horizontal scaling (env: %s)", EnvStateless))
	fs.StringVar(&cfg.LogLevel, "log-level", DefaultLogLevel,
		fmt.Sprintf("Log level: debug, info, warn, error (env: %s)", EnvLogLevel))

	fs.StringVar(&cfg.PostgresDSN, "postgres-dsn", "",
		fmt.Sprintf("Optional PostgreSQL DSN; enables query_postgres tool when set (env: %s)", EnvPostgresDSN))
	fs.IntVar(&cfg.PGMaxRows, "pg-max-rows", DefaultPGMaxRows,
		fmt.Sprintf("Maximum rows returned by query_postgres, 1..%d (env: %s)", MaxPGMaxRows, EnvPGMaxRows))
	fs.Int64Var(&cfg.PGMaxResultBytes, "pg-max-result-bytes", DefaultPGMaxResultBytes,
		fmt.Sprintf("Maximum serialized result bytes returned by query_postgres, 1..%d (env: %s)", MaxPGMaxResultBytes, EnvPGMaxResultBytes))
	fs.DurationVar(&cfg.PGQueryTimeout, "pg-query-timeout", DefaultPGQueryTimeout,
		fmt.Sprintf("Query execution timeout for query_postgres (env: %s)", EnvPGQueryTimeout))

	fs.StringVar(&allowedHostsRaw, "allowed-hosts", "",
		fmt.Sprintf("Optional comma-separated host allowlist; enables call_rest_api tool when set (env: %s)", EnvAllowedHosts))
	fs.DurationVar(&cfg.HTTPTimeout, "http-timeout", DefaultHTTPTimeout,
		fmt.Sprintf("HTTP request timeout for call_rest_api (env: %s)", EnvHTTPTimeout))
	fs.Int64Var(&cfg.HTTPMaxBodyBytes, "http-max-body-bytes", DefaultHTTPMaxBodyBytes,
		fmt.Sprintf("Maximum response body bytes read by call_rest_api (env: %s)", EnvHTTPMaxBodyBytes))

	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}

	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})

	if !setFlags["transport"] {
		if v := getenv(EnvTransport); v != "" {
			cfg.Transport = v
		}
	}
	if !setFlags["addr"] {
		if v := getenv(EnvAddr); v != "" {
			cfg.Addr = v
		}
	}
	if !setFlags["auth-token"] {
		if v := getenv(EnvAuthToken); v != "" {
			cfg.AuthToken = v
		}
	}
	if !setFlags["stateless"] {
		if v := strings.TrimSpace(getenv(EnvStateless)); v != "" {
			parsed, err := strconv.ParseBool(v)
			if err != nil {
				return Config{}, fmt.Errorf("invalid %s value %q: %w", EnvStateless, v, err)
			}
			cfg.Stateless = parsed
		}
	}
	if !setFlags["log-level"] {
		if v := getenv(EnvLogLevel); v != "" {
			cfg.LogLevel = v
		}
	}

	if !setFlags["postgres-dsn"] {
		if v := getenv(EnvPostgresDSN); v != "" {
			cfg.PostgresDSN = v
		}
	}
	if !setFlags["pg-max-rows"] {
		if v := strings.TrimSpace(getenv(EnvPGMaxRows)); v != "" {
			parsed, err := strconv.Atoi(v)
			if err != nil {
				return Config{}, fmt.Errorf("invalid %s value %q: %w", EnvPGMaxRows, v, err)
			}
			cfg.PGMaxRows = parsed
		}
	}
	if !setFlags["pg-max-result-bytes"] {
		if v := strings.TrimSpace(getenv(EnvPGMaxResultBytes)); v != "" {
			parsed, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return Config{}, fmt.Errorf("invalid %s value %q: %w", EnvPGMaxResultBytes, v, err)
			}
			cfg.PGMaxResultBytes = parsed
		}
	}
	if !setFlags["pg-query-timeout"] {
		if v := strings.TrimSpace(getenv(EnvPGQueryTimeout)); v != "" {
			parsed, err := time.ParseDuration(v)
			if err != nil {
				return Config{}, fmt.Errorf("invalid %s value %q: %w", EnvPGQueryTimeout, v, err)
			}
			cfg.PGQueryTimeout = parsed
		}
	}

	if !setFlags["allowed-hosts"] {
		if v := getenv(EnvAllowedHosts); v != "" {
			allowedHostsRaw = v
		}
	}
	if !setFlags["http-timeout"] {
		if v := strings.TrimSpace(getenv(EnvHTTPTimeout)); v != "" {
			parsed, err := time.ParseDuration(v)
			if err != nil {
				return Config{}, fmt.Errorf("invalid %s value %q: %w", EnvHTTPTimeout, v, err)
			}
			cfg.HTTPTimeout = parsed
		}
	}
	if !setFlags["http-max-body-bytes"] {
		if v := strings.TrimSpace(getenv(EnvHTTPMaxBodyBytes)); v != "" {
			parsed, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return Config{}, fmt.Errorf("invalid %s value %q: %w", EnvHTTPMaxBodyBytes, v, err)
			}
			cfg.HTTPMaxBodyBytes = parsed
		}
	}

	hosts, err := parseAllowedHosts(allowedHostsRaw)
	if err != nil {
		return Config{}, err
	}
	cfg.AllowedHosts = hosts

	if err := cfg.normalizeAndValidate(); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

func (c *Config) normalizeAndValidate() error {
	c.Transport = strings.ToLower(strings.TrimSpace(c.Transport))
	switch c.Transport {
	case TransportStdio, TransportHTTP:
	default:
		return fmt.Errorf("invalid transport %q: must be %q or %q", c.Transport, TransportStdio, TransportHTTP)
	}

	c.Addr = strings.TrimSpace(c.Addr)
	if c.Transport == TransportHTTP && c.Addr == "" {
		return errors.New("addr must not be empty when transport is http")
	}

	c.LogLevel = strings.ToLower(strings.TrimSpace(c.LogLevel))
	if c.LogLevel == "" {
		c.LogLevel = DefaultLogLevel
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "warning", "error":
	default:
		return fmt.Errorf("invalid log-level %q: must be debug, info, warn, or error", c.LogLevel)
	}

	c.PostgresDSN = strings.TrimSpace(c.PostgresDSN)
	if c.PGMaxRows < 1 || c.PGMaxRows > MaxPGMaxRows {
		return fmt.Errorf("invalid pg-max-rows %d: must be between 1 and %d", c.PGMaxRows, MaxPGMaxRows)
	}
	if c.PGMaxResultBytes <= 0 || c.PGMaxResultBytes > MaxPGMaxResultBytes {
		return fmt.Errorf("invalid pg-max-result-bytes %d: must be between 1 and %d", c.PGMaxResultBytes, MaxPGMaxResultBytes)
	}
	if c.PGQueryTimeout <= 0 {
		return fmt.Errorf("invalid pg-query-timeout %v: must be positive", c.PGQueryTimeout)
	}

	if c.HTTPTimeout <= 0 {
		return fmt.Errorf("invalid http-timeout %v: must be positive", c.HTTPTimeout)
	}
	if c.HTTPMaxBodyBytes <= 0 || c.HTTPMaxBodyBytes > MaxHTTPMaxBodyBytes {
		return fmt.Errorf("invalid http-max-body-bytes %d: must be between 1 and %d", c.HTTPMaxBodyBytes, MaxHTTPMaxBodyBytes)
	}

	return nil
}

func parseAllowedHosts(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}

	parts := strings.Split(raw, ",")
	seen := make(map[string]struct{}, len(parts))
	hosts := make([]string, 0, len(parts))

	for _, part := range parts {
		entry := strings.ToLower(strings.TrimSpace(part))
		if entry == "" {
			continue
		}
		if err := validateAllowedHostEntry(entry); err != nil {
			return nil, fmt.Errorf("invalid allowed-hosts entry %q: %w", part, err)
		}
		if _, exists := seen[entry]; exists {
			continue
		}
		seen[entry] = struct{}{}
		hosts = append(hosts, entry)
	}

	if len(hosts) == 0 {
		return nil, nil
	}
	return hosts, nil
}

func validateAllowedHostEntry(entry string) error {
	if strings.Contains(entry, "://") ||
		strings.ContainsAny(entry, "/?#@\\%* \t\r\n") {
		return errors.New("must be a bare host or host:port without scheme, path, wildcard, or whitespace")
	}
	for i := 0; i < len(entry); i++ {
		if entry[i] < 0x20 || entry[i] == 0x7f {
			return errors.New("must not contain control characters")
		}
	}

	// Allow host:port form (including bracketed IPv6 like [::1]:8080).
	if host, portStr, err := net.SplitHostPort(entry); err == nil {
		if strings.TrimSpace(host) == "" {
			return errors.New("empty host")
		}
		if strings.ContainsAny(host, "[]") {
			return errors.New("invalid brackets in host")
		}
		port, portErr := strconv.Atoi(portStr)
		if portErr != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid port %q", portStr)
		}
		if strings.Contains(host, ":") {
			if _, ipErr := netip.ParseAddr(host); ipErr != nil {
				return errors.New("invalid IPv6 address")
			}
		}
		return nil
	}

	// Bracketed bare host must wrap a valid IPv6 literal with matching brackets.
	if strings.ContainsAny(entry, "[]") {
		if !strings.HasPrefix(entry, "[") || !strings.HasSuffix(entry, "]") {
			return errors.New("unbalanced brackets in host")
		}
		inner := entry[1 : len(entry)-1]
		if inner == "" || strings.ContainsAny(inner, "[]") {
			return errors.New("invalid bracketed host")
		}
		addr, err := netip.ParseAddr(inner)
		if err != nil || !addr.Is6() {
			return errors.New("bracketed host must be a valid IPv6 address")
		}
		return nil
	}

	if strings.Contains(entry, ":") {
		if _, err := netip.ParseAddr(entry); err != nil {
			return errors.New("invalid host or IPv6 address")
		}
	}
	return nil
}
