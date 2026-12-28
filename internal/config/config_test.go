package config_test

import (
	"bytes"
	"errors"
	"flag"
	"strings"
	"testing"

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
}

func TestLoadFromEnvironment(t *testing.T) {
	env := envMap(map[string]string{
		config.EnvTransport: "HTTP",
		config.EnvAddr:      "127.0.0.1:9090",
		config.EnvAuthToken: "env-secret-token",
		config.EnvStateless: "false",
		config.EnvLogLevel:  "DEBUG",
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
}

func TestLoadFlagsOverrideEnvironment(t *testing.T) {
	env := envMap(map[string]string{
		config.EnvTransport: "http",
		config.EnvAddr:      ":9999",
		config.EnvAuthToken: "env-secret",
		config.EnvStateless: "not-a-bool",
		config.EnvLogLevel:  "error",
	})

	args := []string{
		"--transport", "stdio",
		"--addr", "127.0.0.1:7070",
		"--auth-token=",
		"--stateless=false",
		"--log-level", "warn",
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
}

func TestLoadPartialFlagOverridePreservesOtherEnvVars(t *testing.T) {
	env := envMap(map[string]string{
		config.EnvTransport: "http",
		config.EnvAddr:      ":8081",
		config.EnvAuthToken: "env-token",
		config.EnvStateless: "false",
	})

	cfg, err := config.Load([]string{"--addr", ":8082"}, env, nil)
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
	for _, flagName := range []string{"transport", "addr", "auth-token", "stateless", "log-level"} {
		if !strings.Contains(usage, flagName) {
			t.Errorf("usage output missing flag %q:\n%s", flagName, usage)
		}
	}
}
