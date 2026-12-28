package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

const (
	// TransportStdio serves MCP over stdin/stdout JSON-RPC framing.
	TransportStdio = "stdio"
	// TransportHTTP serves MCP over the Streamable HTTP transport.
	TransportHTTP = "http"

	DefaultTransport = TransportStdio
	DefaultAddr      = ":8080"
	DefaultStateless = true
	DefaultLogLevel  = "info"

	EnvTransport = "MCP_TRANSPORT"
	EnvAddr      = "MCP_ADDR"
	EnvAuthToken = "MCP_AUTH_TOKEN"
	EnvStateless = "MCP_STATELESS"
	EnvLogLevel  = "MCP_LOG_LEVEL"
)

// Config holds runtime configuration for the MCP server.
type Config struct {
	Transport string
	Addr      string
	AuthToken string
	Stateless bool
	LogLevel  string
}

// AuthEnabled reports whether Bearer authentication is configured.
func (c Config) AuthEnabled() bool {
	return c.AuthToken != ""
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
		Transport: DefaultTransport,
		Addr:      DefaultAddr,
		Stateless: DefaultStateless,
		LogLevel:  DefaultLogLevel,
	}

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

	return nil
}
