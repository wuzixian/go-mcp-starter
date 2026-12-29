package config_test

import (
	"bytes"
	"errors"
	"flag"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wuzixian/go-mcp-starter/internal/config"
)

func envMap(m map[string]string) func(string) string {
	return func(key string) string {
		return m[key]
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := config.Load(nil, envMap(nil), nil)
	if err != nil {
		t.Fatalf("Load returned unexpected error: %v", err)
	}

	if cfg.Transport != config.TransportStdio {
		t.Errorf("Transport = %q, want %q", cfg.Transport, config.TransportStdio)
	}
	if config.DefaultAddr != "127.0.0.1:8080" {
		t.Errorf("DefaultAddr = %q, want %q (loopback default)", config.DefaultAddr, "127.0.0.1:8080")
	}
	if cfg.Addr != config.DefaultAddr {
		t.Errorf("Addr = %q, want %q", cfg.Addr, config.DefaultAddr)
	}
	if cfg.AuthToken != "" {
		t.Errorf("AuthToken = %q, want empty", cfg.AuthToken)
	}
	if cfg.AuthEnabled() {
		t.Error("AuthEnabled() = true, want false")
	}
	if !cfg.Stateless {
		t.Error("Stateless = false, want true")
	}
	if cfg.LogLevel != config.DefaultLogLevel {
		t.Errorf("LogLevel = %q, want %q", cfg.LogLevel, config.DefaultLogLevel)
	}
	if cfg.PostgresDSN != "" || cfg.PostgresEnabled() {
		t.Errorf("expected Postgres disabled by default, got DSN=%q", cfg.PostgresDSN)
	}
	if cfg.PGMaxRows != config.DefaultPGMaxRows {
		t.Errorf("PGMaxRows = %d, want %d", cfg.PGMaxRows, config.DefaultPGMaxRows)
	}
	if cfg.PGMaxResultBytes != config.DefaultPGMaxResultBytes {
		t.Errorf("PGMaxResultBytes = %d, want %d", cfg.PGMaxResultBytes, config.DefaultPGMaxResultBytes)
	}
	if cfg.PGQueryTimeout != config.DefaultPGQueryTimeout {
		t.Errorf("PGQueryTimeout = %v, want %v", cfg.PGQueryTimeout, config.DefaultPGQueryTimeout)
	}
	if len(cfg.AllowedHosts) != 0 || cfg.RestAPIEnabled() {
		t.Errorf("expected RestAPI disabled by default, got AllowedHosts=%v", cfg.AllowedHosts)
	}
	if cfg.HTTPTimeout != config.DefaultHTTPTimeout {
		t.Errorf("HTTPTimeout = %v, want %v", cfg.HTTPTimeout, config.DefaultHTTPTimeout)
	}
	if cfg.HTTPMaxBodyBytes != config.DefaultHTTPMaxBodyBytes {
		t.Errorf("HTTPMaxBodyBytes = %d, want %d", cfg.HTTPMaxBodyBytes, config.DefaultHTTPMaxBodyBytes)
	}
}

func TestLoadFromEnvironment(t *testing.T) {
	env := envMap(map[string]string{
		config.EnvTransport:        "HTTP",
		config.EnvAddr:             "127.0.0.1:9090",
		config.EnvAuthToken:        "env-secret-token",
		config.EnvStateless:        "false",
		config.EnvLogLevel:         "DEBUG",
		config.EnvPostgresDSN:      "postgres://user:pass@localhost:5432/app?sslmode=disable",
		config.EnvPGMaxRows:        "250",
		config.EnvPGMaxResultBytes: "2097152",
		config.EnvPGQueryTimeout:   "12s",
		config.EnvAllowedHosts:     "API.GITHUB.COM, httpbin.org, api.github.com, example.com:8443",
		config.EnvHTTPTimeout:      "15s",
		config.EnvHTTPMaxBodyBytes: "524288",
	})

	cfg, err := config.Load(nil, env, nil)
	if err != nil {
		t.Fatalf("Load returned unexpected error: %v", err)
	}

	if cfg.Transport != config.TransportHTTP {
		t.Errorf("Transport = %q, want %q", cfg.Transport, config.TransportHTTP)
	}
	if cfg.Addr != "127.0.0.1:9090" {
		t.Errorf("Addr = %q, want %q", cfg.Addr, "127.0.0.1:9090")
	}
	if cfg.AuthToken != "env-secret-token" {
		t.Errorf("AuthToken = %q, want %q", cfg.AuthToken, "env-secret-token")
	}
	if !cfg.AuthEnabled() {
		t.Error("AuthEnabled() = false, want true")
	}
	if cfg.Stateless {
		t.Error("Stateless = true, want false")
	}
	if cfg.LogLevel != "debug" {
		t.Errorf("LogLevel = %q, want %q", cfg.LogLevel, "debug")
	}
	if !cfg.PostgresEnabled() || cfg.PostgresDSN != "postgres://user:pass@localhost:5432/app?sslmode=disable" {
		t.Errorf("unexpected PostgresDSN = %q", cfg.PostgresDSN)
	}
	if cfg.PGMaxRows != 250 {
		t.Errorf("PGMaxRows = %d, want 250", cfg.PGMaxRows)
	}
	if cfg.PGMaxResultBytes != 2097152 {
		t.Errorf("PGMaxResultBytes = %d, want 2097152", cfg.PGMaxResultBytes)
	}
	if cfg.PGQueryTimeout != 12*time.Second {
		t.Errorf("PGQueryTimeout = %v, want 12s", cfg.PGQueryTimeout)
	}
	wantHosts := []string{"api.github.com", "httpbin.org", "example.com:8443"}
	if !cfg.RestAPIEnabled() || !reflect.DeepEqual(cfg.AllowedHosts, wantHosts) {
		t.Errorf("AllowedHosts = %v, want %v", cfg.AllowedHosts, wantHosts)
	}
	if cfg.HTTPTimeout != 15*time.Second {
		t.Errorf("HTTPTimeout = %v, want 15s", cfg.HTTPTimeout)
	}
	if cfg.HTTPMaxBodyBytes != 524288 {
		t.Errorf("HTTPMaxBodyBytes = %d, want 524288", cfg.HTTPMaxBodyBytes)
	}
}

func TestLoadFlagsOverrideEnvironment(t *testing.T) {
	env := envMap(map[string]string{
		config.EnvTransport:        "http",
		config.EnvAddr:             ":9999",
		config.EnvAuthToken:        "env-secret",
		config.EnvStateless:        "not-a-bool",
		config.EnvLogLevel:         "error",
		config.EnvPostgresDSN:      "postgres://env/db",
		config.EnvPGMaxRows:        "not-an-int",
		config.EnvPGMaxResultBytes: "not-an-int64",
		config.EnvPGQueryTimeout:   "not-a-duration",
		config.EnvAllowedHosts:     "https://invalid-env-host",
		config.EnvHTTPTimeout:      "bad-dur",
		config.EnvHTTPMaxBodyBytes: "bad-int",
	})

	args := []string{
		"--transport", "stdio",
		"--addr", "127.0.0.1:7070",
		"--auth-token=",
		"--stateless=false",
		"--log-level", "warn",
		"--postgres-dsn=",
		"--pg-max-rows", "50",
		"--pg-max-result-bytes", "1048576",
		"--pg-query-timeout", "3s",
		"--allowed-hosts", "httpbin.org",
		"--http-timeout", "8s",
		"--http-max-body-bytes", "65536",
	}

	cfg, err := config.Load(args, env, nil)
	if err != nil {
		t.Fatalf("Load returned unexpected error: %v", err)
	}

	if cfg.Transport != config.TransportStdio {
		t.Errorf("Transport = %q, want %q", cfg.Transport, config.TransportStdio)
	}
	if cfg.Addr != "127.0.0.1:7070" {
		t.Errorf("Addr = %q, want %q", cfg.Addr, "127.0.0.1:7070")
	}
	if cfg.AuthToken != "" {
		t.Errorf("AuthToken = %q, want empty string overridden by --auth-token=", cfg.AuthToken)
	}
	if cfg.Stateless {
		t.Error("Stateless = true, want false")
	}
	if cfg.LogLevel != "warn" {
		t.Errorf("LogLevel = %q, want %q", cfg.LogLevel, "warn")
	}
	if cfg.PostgresEnabled() {
		t.Errorf("PostgresDSN = %q, want empty overridden by --postgres-dsn=", cfg.PostgresDSN)
	}
	if cfg.PGMaxRows != 50 {
		t.Errorf("PGMaxRows = %d, want 50", cfg.PGMaxRows)
	}
	if cfg.PGMaxResultBytes != 1048576 {
		t.Errorf("PGMaxResultBytes = %d, want 1048576", cfg.PGMaxResultBytes)
	}
	if cfg.PGQueryTimeout != 3*time.Second {
		t.Errorf("PGQueryTimeout = %v, want 3s", cfg.PGQueryTimeout)
	}
	if !reflect.DeepEqual(cfg.AllowedHosts, []string{"httpbin.org"}) {
		t.Errorf("AllowedHosts = %v, want [httpbin.org]", cfg.AllowedHosts)
	}
	if cfg.HTTPTimeout != 8*time.Second {
		t.Errorf("HTTPTimeout = %v, want 8s", cfg.HTTPTimeout)
	}
	if cfg.HTTPMaxBodyBytes != 65536 {
		t.Errorf("HTTPMaxBodyBytes = %d, want 65536", cfg.HTTPMaxBodyBytes)
	}
}

func TestLoadPartialFlagOverridePreservesOtherEnvVars(t *testing.T) {
	env := envMap(map[string]string{
		config.EnvTransport:    "http",
		config.EnvAddr:         ":8081",
		config.EnvAuthToken:    "env-token",
		config.EnvStateless:    "false",
		config.EnvPostgresDSN:  "postgres://localhost/test",
		config.EnvPGMaxRows:    "200",
		config.EnvAllowedHosts: "api.github.com",
		config.EnvHTTPTimeout:  "7s",
	})

	cfg, err := config.Load([]string{"--addr", ":8082", "--pg-max-rows", "150"}, env, nil)
	if err != nil {
		t.Fatalf("Load returned unexpected error: %v", err)
	}

	if cfg.Transport != config.TransportHTTP {
		t.Errorf("Transport = %q, want %q", cfg.Transport, config.TransportHTTP)
	}
	if cfg.Addr != ":8082" {
		t.Errorf("Addr = %q, want %q", cfg.Addr, ":8082")
	}
	if cfg.AuthToken != "env-token" {
		t.Errorf("AuthToken = %q, want %q", cfg.AuthToken, "env-token")
	}
	if cfg.Stateless {
		t.Error("Stateless = true, want false")
	}
	if cfg.PostgresDSN != "postgres://localhost/test" {
		t.Errorf("PostgresDSN = %q, want preserved env DSN", cfg.PostgresDSN)
	}
	if cfg.PGMaxRows != 150 {
		t.Errorf("PGMaxRows = %d, want 150", cfg.PGMaxRows)
	}
	if !reflect.DeepEqual(cfg.AllowedHosts, []string{"api.github.com"}) {
		t.Errorf("AllowedHosts = %v, want [api.github.com]", cfg.AllowedHosts)
	}
	if cfg.HTTPTimeout != 7*time.Second {
		t.Errorf("HTTPTimeout = %v, want 7s", cfg.HTTPTimeout)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		env     map[string]string
		wantSub string
	}{
		{
			name:    "invalid transport via flag",
			args:    []string{"--transport", "sse"},
			wantSub: "invalid transport",
		},
		{
			name:    "invalid transport via env",
			env:     map[string]string{config.EnvTransport: "websocket"},
			wantSub: "invalid transport",
		},
		{
			name:    "empty addr in http mode",
			args:    []string{"--transport", "http", "--addr", "   "},
			wantSub: "addr must not be empty",
		},
		{
			name:    "invalid stateless env",
			env:     map[string]string{config.EnvStateless: "maybe"},
			wantSub: config.EnvStateless,
		},
		{
			name:    "invalid log level",
			args:    []string{"--log-level", "trace"},
			wantSub: "invalid log-level",
		},
		{
			name:    "pg-max-rows exceeds 1000",
			args:    []string{"--pg-max-rows", "1001"},
			wantSub: "invalid pg-max-rows",
		},
		{
			name:    "pg-max-rows zero",
			env:     map[string]string{config.EnvPGMaxRows: "0"},
			wantSub: "invalid pg-max-rows",
		},
		{
			name:    "pg-max-rows non-integer env",
			env:     map[string]string{config.EnvPGMaxRows: "abc"},
			wantSub: config.EnvPGMaxRows,
		},
		{
			name:    "pg-max-result-bytes zero",
			args:    []string{"--pg-max-result-bytes", "0"},
			wantSub: "invalid pg-max-result-bytes",
		},
		{
			name:    "pg-max-result-bytes exceeds cap",
			args:    []string{"--pg-max-result-bytes", "16777217"},
			wantSub: "invalid pg-max-result-bytes",
		},
		{
			name:    "pg-max-result-bytes invalid env",
			env:     map[string]string{config.EnvPGMaxResultBytes: "4MiB"},
			wantSub: config.EnvPGMaxResultBytes,
		},
		{
			name:    "pg-query-timeout non-positive",
			args:    []string{"--pg-query-timeout", "0s"},
			wantSub: "invalid pg-query-timeout",
		},
		{
			name:    "pg-query-timeout invalid env",
			env:     map[string]string{config.EnvPGQueryTimeout: "five"},
			wantSub: config.EnvPGQueryTimeout,
		},
		{
			name:    "allowed-hosts with scheme rejected",
			env:     map[string]string{config.EnvAllowedHosts: "https://api.github.com"},
			wantSub: "invalid allowed-hosts",
		},
		{
			name:    "allowed-hosts with path rejected",
			args:    []string{"--allowed-hosts", "api.github.com/users"},
			wantSub: "invalid allowed-hosts",
		},
		{
			name:    "allowed-hosts with wildcard rejected",
			args:    []string{"--allowed-hosts", "*.github.com"},
			wantSub: "invalid allowed-hosts",
		},
		{
			name:    "allowed-hosts with unbalanced bracket rejected",
			args:    []string{"--allowed-hosts", "[::1"},
			wantSub: "invalid allowed-hosts",
		},
		{
			name:    "allowed-hosts with bracketed hostname rejected",
			args:    []string{"--allowed-hosts", "[api.github.com]"},
			wantSub: "invalid allowed-hosts",
		},
		{
			name:    "allowed-hosts with ipv6 zone rejected",
			args:    []string{"--allowed-hosts", "[fe80::1%eth0]:8080"},
			wantSub: "invalid allowed-hosts",
		},
		{
			name:    "http-timeout negative",
			args:    []string{"--http-timeout", "-1s"},
			wantSub: "invalid http-timeout",
		},
		{
			name:    "http-timeout invalid env",
			env:     map[string]string{config.EnvHTTPTimeout: "fast"},
			wantSub: config.EnvHTTPTimeout,
		},
		{
			name:    "http-max-body-bytes zero",
			args:    []string{"--http-max-body-bytes", "0"},
			wantSub: "invalid http-max-body-bytes",
		},
		{
			name:    "http-max-body-bytes exceeds cap",
			args:    []string{"--http-max-body-bytes", "10485761"},
			wantSub: "invalid http-max-body-bytes",
		},
		{
			name:    "http-max-body-bytes invalid env",
			env:     map[string]string{config.EnvHTTPMaxBodyBytes: "1MB"},
			wantSub: config.EnvHTTPMaxBodyBytes,
		},
		{
			name:    "unexpected positional argument",
			args:    []string{"extra-arg"},
			wantSub: "unexpected positional arguments",
		},
		{
			name:    "unknown flag",
			args:    []string{"--does-not-exist"},
			wantSub: "flag provided but not defined",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			_, err := config.Load(tc.args, envMap(tc.env), &out)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestLoadHelpWritesToProvidedOutput(t *testing.T) {
	var out bytes.Buffer
	_, err := config.Load([]string{"--help"}, envMap(nil), &out)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("err = %v, want flag.ErrHelp", err)
	}
	usage := out.String()
	for _, flagName := range []string{
		"transport", "addr", "auth-token", "stateless", "log-level",
		"postgres-dsn", "pg-max-rows", "pg-max-result-bytes", "pg-query-timeout",
		"allowed-hosts", "http-timeout", "http-max-body-bytes",
	} {
		if !strings.Contains(usage, flagName) {
			t.Errorf("usage output missing flag %q:\n%s", flagName, usage)
		}
	}
}

func TestConfigLogValueRedactsSecrets(t *testing.T) {
	cfg, err := config.Load(nil, envMap(map[string]string{
		config.EnvAuthToken:    "secret-bearer-token-value",
		config.EnvPostgresDSN:  "postgres://admin:supersecretpass@db.local:5432/app",
		config.EnvAllowedHosts: "[2001:4860:4860::8888],[2001:4860:4860::8888]:443",
	}), nil)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	logger.Info("loaded config", slog.Any("config", cfg))

	out := buf.String()
	for _, secret := range []string{"secret-bearer-token-value", "supersecretpass", "postgres://"} {
		if strings.Contains(out, secret) {
			t.Fatalf("Config LogValue leaked %q: %s", secret, out)
		}
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] markers in config log, got: %s", out)
	}
}
