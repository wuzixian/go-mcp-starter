package transport_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wuzixian/go-mcp-starter/internal/server"
	"github.com/wuzixian/go-mcp-starter/internal/transport"
)

func parseJSONLogLines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("failed to parse JSON log line %q: %v", line, err)
		}
		out = append(out, entry)
	}
	return out
}

func TestRecoveryMiddleware(t *testing.T) {
	t.Run("recovers panic, logs stack, returns generic 500 JSON without leaking internals", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		secretToken := "super-secret-bearer-token-98765"
		panicSecret := "internal db password leaked in panic"

		panickingHandler := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			panic(errors.New(panicSecret))
		})

		handler := transport.RecoveryMiddleware(logger, panickingHandler)

		req := httptest.NewRequest(http.MethodPost, "/mcp?token=query-secret-val", nil)
		req.RemoteAddr = "203.0.113.10:54321"
		req.Header.Set("Authorization", "Bearer "+secretToken)
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}

		bodyStr := rec.Body.String()
		var respBody map[string]string
		if err := json.Unmarshal([]byte(bodyStr), &respBody); err != nil {
			t.Fatalf("response body is not valid JSON: %q (%v)", bodyStr, err)
		}
		if respBody["error"] != "internal server error" {
			t.Errorf("error = %q, want %q", respBody["error"], "internal server error")
		}
		// Ensure response does not leak panic details or stack trace to the client.
		for _, leaked := range []string{panicSecret, "goroutine", ".go:", secretToken} {
			if strings.Contains(bodyStr, leaked) {
				t.Errorf("500 response body leaked %q: %s", leaked, bodyStr)
			}
		}

		// Verify structured error log contains stack trace and safe request metadata.
		rawLog := logBuf.String()
		if strings.Contains(rawLog, secretToken) || strings.Contains(rawLog, "query-secret-val") {
			t.Fatalf("panic recovery log leaked sensitive credential: %s", rawLog)
		}

		entries := parseJSONLogLines(t, rawLog)
		if len(entries) != 1 {
			t.Fatalf("expected 1 log entry, got %d: %s", len(entries), rawLog)
		}
		entry := entries[0]
		if entry["level"] != "ERROR" {
			t.Errorf("log level = %v, want ERROR", entry["level"])
		}
		if entry["method"] != http.MethodPost {
			t.Errorf("method = %v, want POST", entry["method"])
		}
		if entry["path"] != "/mcp" {
			t.Errorf("path = %v, want /mcp", entry["path"])
		}
		if entry["remote_addr"] != "203.0.113.10:54321" {
			t.Errorf("remote_addr = %v, want 203.0.113.10:54321", entry["remote_addr"])
		}
		stackStr, _ := entry["stack"].(string)
		if !strings.Contains(stackStr, "goroutine") {
			t.Errorf("expected stack trace in error log, got: %q", stackStr)
		}
		if panicVal, _ := entry["panic"].(string); !strings.Contains(panicVal, panicSecret) {
			t.Errorf("expected panic value in error log, got: %q", panicVal)
		}
	})

	t.Run("passes through normal requests untouched", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		okHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Custom", "preserved")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})

		handler := transport.RecoveryMiddleware(logger, okHandler)
		req := httptest.NewRequest(http.MethodPost, "/items", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusCreated)
		}
		if rec.Header().Get("X-Custom") != "preserved" {
			t.Errorf("X-Custom header = %q, want preserved", rec.Header().Get("X-Custom"))
		}
		if rec.Body.String() != `{"ok":true}` {
			t.Errorf("body = %q, want %q", rec.Body.String(), `{"ok":true}`)
		}
		if logBuf.Len() != 0 {
			t.Errorf("expected no error logs on healthy request, got: %s", logBuf.String())
		}
	})

	t.Run("re-panics http.ErrAbortHandler per net/http contract", func(t *testing.T) {
		handler := transport.RecoveryMiddleware(nil, http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			panic(http.ErrAbortHandler)
		}))

		defer func() {
			r := recover()
			if r != http.ErrAbortHandler {
				t.Fatalf("recover() = %v, want http.ErrAbortHandler", r)
			}
		}()

		req := httptest.NewRequest(http.MethodGet, "/stream", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
	})

	t.Run("does not overwrite response if headers were already sent before panic", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		handler := transport.RecoveryMiddleware(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte("partial"))
			panic("late failure")
		}))

		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusAccepted)
		}
		if rec.Body.String() != "partial" {
			t.Fatalf("body = %q, want %q", rec.Body.String(), "partial")
		}
		entries := parseJSONLogLines(t, logBuf.String())
		if len(entries) != 1 || entries[0]["level"] != "ERROR" {
			t.Fatalf("expected 1 ERROR log entry, got: %s", logBuf.String())
		}
	})
}

func TestRequestLoggingMiddleware(t *testing.T) {
	t.Run("logs method, path, status, duration_ms, remote_addr and redacts all credentials", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

		const (
			bearerSecret = "tok_live_never_log_this_secret_value"
			apiKeySecret = "api_key_sensitive_42"
			cookieSecret = "session_cookie_sensitive_99"
			querySecret  = "query_param_sensitive_77"
		)

		next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(2 * time.Millisecond)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte("accepted"))
		})

		handler := transport.RequestLoggingMiddleware(logger, next)

		req := httptest.NewRequest(http.MethodPost, "/mcp?access_token="+querySecret, strings.NewReader(`{"secret":"payload"}`))
		req.RemoteAddr = "198.51.100.42:40001"
		req.Header.Set("Authorization", "Bearer "+bearerSecret)
		req.Header.Set("X-API-Key", apiKeySecret)
		req.Header.Set("Cookie", "sid="+cookieSecret)
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusAccepted)
		}

		rawLog := logBuf.String()
		for _, forbidden := range []string{
			"Authorization",
			"authorization",
			"Bearer",
			bearerSecret,
			apiKeySecret,
			cookieSecret,
			querySecret,
		} {
			if strings.Contains(rawLog, forbidden) {
				t.Errorf("request log leaked sensitive string %q: %s", forbidden, rawLog)
			}
		}

		entries := parseJSONLogLines(t, rawLog)
		if len(entries) != 1 {
			t.Fatalf("expected 1 log entry, got %d: %s", len(entries), rawLog)
		}
		entry := entries[0]
		if entry["level"] != "INFO" {
			t.Errorf("level = %v, want INFO", entry["level"])
		}
		if entry["method"] != http.MethodPost {
			t.Errorf("method = %v, want POST", entry["method"])
		}
		if entry["path"] != "/mcp" {
			t.Errorf("path = %v, want /mcp", entry["path"])
		}
		if status, ok := entry["status"].(float64); !ok || int(status) != http.StatusAccepted {
			t.Errorf("status = %v, want %d", entry["status"], http.StatusAccepted)
		}
		if dur, ok := entry["duration_ms"].(float64); !ok || dur < 0 {
			t.Errorf("duration_ms = %v, want non-negative number", entry["duration_ms"])
		}
		if entry["remote_addr"] != "198.51.100.42:40001" {
			t.Errorf("remote_addr = %v, want 198.51.100.42:40001", entry["remote_addr"])
		}
	})

	t.Run("defaults status to 200 when handler writes body without explicit WriteHeader", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

		handler := transport.RequestLoggingMiddleware(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}))

		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		entries := parseJSONLogLines(t, logBuf.String())
		if len(entries) != 1 {
			t.Fatalf("expected 1 log entry, got %d", len(entries))
		}
		if int(entries[0]["status"].(float64)) != http.StatusOK {
			t.Errorf("status = %v, want 200", entries[0]["status"])
		}
	})

	t.Run("supports http.Flusher and http.ResponseController unwrapping for SSE", func(t *testing.T) {
		handler := transport.RequestLoggingMiddleware(nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			rc := http.NewResponseController(w)
			if err := rc.Flush(); err != nil {
				t.Errorf("ResponseController.Flush failed: %v", err)
			}
			if flusher, ok := w.(http.Flusher); !ok {
				t.Errorf("ResponseWriter does not implement http.Flusher")
			} else {
				flusher.Flush()
			}
		}))

		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if !rec.Flushed {
			t.Error("expected underlying ResponseRecorder to be flushed")
		}
	})
}

func TestComposedLoggingAndRecoveryMiddleware(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	const token = "composed-secret-token"
	chain := transport.RequestLoggingMiddleware(
		logger,
		transport.RecoveryMiddleware(
			logger,
			transport.BearerAuthMiddleware(token, http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
				panic("unexpected crash in mcp handler")
			})),
		),
	)

	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()

	chain.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}

	rawLog := logBuf.String()
	if strings.Contains(rawLog, token) || strings.Contains(rawLog, "Authorization") || strings.Contains(rawLog, "Bearer "+token) {
		t.Fatalf("composed middleware logs leaked Bearer token: %s", rawLog)
	}

	entries := parseJSONLogLines(t, rawLog)
	if len(entries) != 2 {
		t.Fatalf("expected 2 log entries (panic ERROR + access INFO), got %d: %s", len(entries), rawLog)
	}
	if entries[0]["level"] != "ERROR" {
		t.Errorf("first entry level = %v, want ERROR", entries[0]["level"])
	}
	if entries[1]["level"] != "INFO" {
		t.Errorf("second entry level = %v, want INFO", entries[1]["level"])
	}
	if int(entries[1]["status"].(float64)) != http.StatusInternalServerError {
		t.Errorf("access log status = %v, want 500", entries[1]["status"])
	}
}

func TestNewHTTPHandlerLogsRequestsWithoutLeakingAuthToken(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	const authToken = "handler-secret-token-xyz"
	srv := server.New(server.Config{})
	handler := transport.NewHTTPHandler(srv.MCPServer(), transport.HTTPOptions{
		AuthToken: authToken,
		Stateless: true,
		Logger:    logger,
	})

	// Unauthorized POST /mcp with wrong token.
	req := httptest.NewRequest(http.MethodPost, transport.MCPPath, strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer wrong-secret-attempt")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}

	// Unauthenticated GET /healthz.
	healthReq := httptest.NewRequest(http.MethodGet, transport.HealthzPath, nil)
	healthRec := httptest.NewRecorder()
	handler.ServeHTTP(healthRec, healthReq)
	if healthRec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", healthRec.Code)
	}

	rawLog := logBuf.String()
	for _, secret := range []string{authToken, "wrong-secret-attempt", "Bearer", "Authorization"} {
		if strings.Contains(rawLog, secret) {
			t.Errorf("NewHTTPHandler logs leaked %q: %s", secret, rawLog)
		}
	}

	entries := parseJSONLogLines(t, rawLog)
	if len(entries) != 2 {
		t.Fatalf("expected 2 access log entries, got %d: %s", len(entries), rawLog)
	}
	if entries[0]["path"] != "/mcp" || int(entries[0]["status"].(float64)) != http.StatusUnauthorized {
		t.Errorf("unexpected first access log: %#v", entries[0])
	}
	if entries[1]["path"] != "/healthz" || int(entries[1]["status"].(float64)) != http.StatusOK {
		t.Errorf("unexpected second access log: %#v", entries[1])
	}
}

func TestMiddlewareEdgeCases(t *testing.T) {
	t.Run("Flush before WriteHeader marks headers sent so later panic does not corrupt stream", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		handler := transport.RecoveryMiddleware(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.(http.Flusher).Flush()
			panic("stream failed after flush")
		}))

		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 after Flush", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("expected no 500 JSON appended to flushed stream, got: %q", rec.Body.String())
		}
	})

	t.Run("1xx informational header does not freeze logged status code", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

		handler := transport.RequestLoggingMiddleware(logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("created"))
		}))

		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		entries := parseJSONLogLines(t, logBuf.String())
		if len(entries) != 1 || int(entries[0]["status"].(float64)) != http.StatusCreated {
			t.Fatalf("expected logged status 201 after 103 Early Hints, got: %s", logBuf.String())
		}
	})

	t.Run("RecoveryMiddleware clears stale Content-Length and Content-Encoding on 500", func(t *testing.T) {
		handler := transport.RecoveryMiddleware(nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "99999")
			w.Header().Set("Content-Encoding", "gzip")
			panic("boom before write")
		}))

		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if got := rec.Header().Get("Content-Length"); got != "" {
			t.Errorf("stale Content-Length not cleared: %q", got)
		}
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Errorf("stale Content-Encoding not cleared: %q", got)
		}
	})

	t.Run("handles synthetic request with nil URL without panicking", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

		chain := transport.RequestLoggingMiddleware(
			logger,
			transport.RecoveryMiddleware(logger, http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
				panic("synthetic panic")
			})),
		)

		req := &http.Request{Method: http.MethodGet}
		rec := httptest.NewRecorder()
		chain.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
	})
}
