package transport_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wuzixian/go-mcp-starter/internal/transport"
)

func TestBearerAuthMiddleware(t *testing.T) {
	const expectedToken = "super-secret-token-123"

	tests := []struct {
		name         string
		configured   string
		authHeader   string
		wantStatus   int
		wantNextCall bool
		wantWWWAuth  string
	}{
		{
			name:         "missing Authorization header returns 401",
			configured:   expectedToken,
			authHeader:   "",
			wantStatus:   http.StatusUnauthorized,
			wantNextCall: false,
			wantWWWAuth:  "Bearer",
		},
		{
			name:         "wrong token returns 401",
			configured:   expectedToken,
			authHeader:   "Bearer wrong-token",
			wantStatus:   http.StatusUnauthorized,
			wantNextCall: false,
			wantWWWAuth:  "Bearer",
		},
		{
			name:         "prefix mismatch token returns 401",
			configured:   expectedToken,
			authHeader:   "Bearer super-secret-token-123-extra",
			wantStatus:   http.StatusUnauthorized,
			wantNextCall: false,
			wantWWWAuth:  "Bearer",
		},
		{
			name:         "missing Bearer scheme returns 401",
			configured:   expectedToken,
			authHeader:   expectedToken,
			wantStatus:   http.StatusUnauthorized,
			wantNextCall: false,
			wantWWWAuth:  "Bearer",
		},
		{
			name:         "lowercase bearer scheme accepted per RFC 9110",
			configured:   expectedToken,
			authHeader:   "bearer " + expectedToken,
			wantStatus:   http.StatusOK,
			wantNextCall: true,
		},
		{
			name:         "uppercase BEARER scheme accepted per RFC 9110",
			configured:   expectedToken,
			authHeader:   "BEARER " + expectedToken,
			wantStatus:   http.StatusOK,
			wantNextCall: true,
		},
		{
			name:         "mixed-case BeArEr scheme accepted per RFC 9110",
			configured:   expectedToken,
			authHeader:   "BeArEr " + expectedToken,
			wantStatus:   http.StatusOK,
			wantNextCall: true,
		},
		{
			name:         "token value remains strictly case-sensitive",
			configured:   expectedToken,
			authHeader:   "Bearer " + "SUPER-SECRET-TOKEN-123",
			wantStatus:   http.StatusUnauthorized,
			wantNextCall: false,
			wantWWWAuth:  "Bearer",
		},
		{
			name:         "tab separator after Bearer scheme rejected",
			configured:   expectedToken,
			authHeader:   "Bearer\t" + expectedToken,
			wantStatus:   http.StatusUnauthorized,
			wantNextCall: false,
			wantWWWAuth:  "Bearer",
		},
		{
			name:         "leading space before Bearer scheme rejected",
			configured:   expectedToken,
			authHeader:   " Bearer " + expectedToken,
			wantStatus:   http.StatusUnauthorized,
			wantNextCall: false,
			wantWWWAuth:  "Bearer",
		},
		{
			name:         "extra space before token rejected",
			configured:   expectedToken,
			authHeader:   "Bearer  " + expectedToken,
			wantStatus:   http.StatusUnauthorized,
			wantNextCall: false,
			wantWWWAuth:  "Bearer",
		},
		{
			name:         "trailing space after token rejected",
			configured:   expectedToken,
			authHeader:   "Bearer " + expectedToken + " ",
			wantStatus:   http.StatusUnauthorized,
			wantNextCall: false,
			wantWWWAuth:  "Bearer",
		},
		{
			name:         "Bearer without space or token rejected",
			configured:   expectedToken,
			authHeader:   "Bearer",
			wantStatus:   http.StatusUnauthorized,
			wantNextCall: false,
			wantWWWAuth:  "Bearer",
		},
		{
			name:         "Basic scheme rejected",
			configured:   expectedToken,
			authHeader:   "Basic dXNlcjpwYXNz",
			wantStatus:   http.StatusUnauthorized,
			wantNextCall: false,
			wantWWWAuth:  "Bearer",
		},
		{
			name:         "Bearer with empty token rejected",
			configured:   expectedToken,
			authHeader:   "Bearer ",
			wantStatus:   http.StatusUnauthorized,
			wantNextCall: false,
			wantWWWAuth:  "Bearer",
		},
		{
			name:         "valid Bearer token allowed",
			configured:   expectedToken,
			authHeader:   "Bearer " + expectedToken,
			wantStatus:   http.StatusOK,
			wantNextCall: true,
		},
		{
			name:         "dev no-token mode allows unauthenticated requests",
			configured:   "",
			authHeader:   "",
			wantStatus:   http.StatusOK,
			wantNextCall: true,
		},
		{
			name:         "dev no-token mode allows requests with arbitrary header",
			configured:   "",
			authHeader:   "Bearer anything",
			wantStatus:   http.StatusOK,
			wantNextCall: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok"))
			})

			handler := transport.BearerAuthMiddleware(tc.configured, next)

			req := httptest.NewRequest(http.MethodPost, transport.MCPPath, nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if called != tc.wantNextCall {
				t.Fatalf("next called = %v, want %v", called, tc.wantNextCall)
			}
			if tc.wantWWWAuth != "" {
				if got := rec.Header().Get("WWW-Authenticate"); got != tc.wantWWWAuth {
					t.Errorf("WWW-Authenticate = %q, want %q", got, tc.wantWWWAuth)
				}
				var payload map[string]string
				if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
					t.Fatalf("expected valid JSON error body, got %q: %v", rec.Body.String(), err)
				}
				if payload["error"] != "unauthorized" {
					t.Errorf("error payload = %#v, want error=unauthorized", payload)
				}
			}
		})
	}
}

func TestBearerAuthMiddlewareRejectsMultipleAuthorizationHeaders(t *testing.T) {
	const token = "super-secret-token-123"
	called := false
	handler := transport.BearerAuthMiddleware(token, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, transport.MCPPath, nil)
	req.Header.Add("Authorization", "Bearer "+token)
	req.Header.Add("Authorization", "Bearer smuggled-second-header")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if called {
		t.Fatal("next handler must not be called when multiple Authorization headers are present")
	}
}
