package transport

import (
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"
)

const internalServerErrorJSON = "{\"error\":\"internal server error\"}\n"

// statusResponseWriter tracks the HTTP response status code and whether headers
// have been written, while preserving http.Flusher and http.ResponseController
// unwrapping for streaming responses such as Streamable HTTP SSE.
type statusResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func newStatusResponseWriter(w http.ResponseWriter) *statusResponseWriter {
	return &statusResponseWriter{
		ResponseWriter: w,
		status:         http.StatusOK,
	}
}

func (w *statusResponseWriter) WriteHeader(statusCode int) {
	if w.wroteHeader {
		return
	}
	w.status = statusCode
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *statusResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

// Flush forwards flushes to the underlying ResponseWriter when it supports
// http.Flusher (required for SSE / Streamable HTTP streaming).
func (w *statusResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap exposes the underlying http.ResponseWriter to http.ResponseController.
func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// RecoveryMiddleware catches panics from next, logs the panic value and stack
// trace as a structured error to logger, and writes a generic 500 JSON response
// without leaking internal details or sensitive request headers to clients.
//
// In accordance with net/http conventions, http.ErrAbortHandler is re-panicked
// rather than converted into a 500 response.
func RecoveryMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srw, ok := w.(*statusResponseWriter)
		if !ok {
			srw = newStatusResponseWriter(w)
		}

		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			if rec == http.ErrAbortHandler {
				panic(rec)
			}

			logger.ErrorContext(r.Context(), "panic recovered in HTTP handler",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.String("remote_addr", r.RemoteAddr),
				slog.String("panic", fmt.Sprint(rec)),
				slog.String("stack", string(debug.Stack())),
			)

			if !srw.wroteHeader {
				srw.Header().Set("Content-Type", "application/json; charset=utf-8")
				srw.WriteHeader(http.StatusInternalServerError)
				_, _ = srw.Write([]byte(internalServerErrorJSON))
			}
		}()

		next.ServeHTTP(srw, r)
	})
}

// RequestLoggingMiddleware emits a structured access log entry for every HTTP
// request with method, path, status, duration_ms, and remote_addr.
//
// Request headers (including Authorization, Cookie, and API keys), query
// parameters, and payloads are intentionally never logged to prevent secret
// leakage.
func RequestLoggingMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		srw := newStatusResponseWriter(w)

		next.ServeHTTP(srw, r)

		logger.InfoContext(r.Context(), "http request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", srw.status),
			slog.Int64("duration_ms", time.Since(start).Milliseconds()),
			slog.String("remote_addr", r.RemoteAddr),
		)
	})
}
