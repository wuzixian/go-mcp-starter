package transport

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

const (
	bearerPrefix          = "Bearer "
	unauthorizedJSONError = "{\"error\":\"unauthorized\"}\n"
)

// BearerAuthMiddleware protects next with strict "Authorization: Bearer <token>"
// validation using constant-time comparison.
//
// When token is empty, authentication is disabled and requests pass through directly.
func BearerAuthMiddleware(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}

	expected := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), bearerPrefix)
		if !ok || subtle.ConstantTimeCompare([]byte(provided), expected) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(unauthorizedJSONError))
			return
		}
		next.ServeHTTP(w, r)
	})
}
