package transport

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
)

const (
	bearerPrefix          = "Bearer "
	unauthorizedJSONError = "{\"error\":\"unauthorized\"}\n"
)

// BearerAuthMiddleware protects next with strict "Authorization: Bearer <token>"
// validation using constant-time SHA-256 digest comparison to prevent both value
// and length timing side channels.
//
// When token is empty, authentication is disabled and requests pass through directly.
func BearerAuthMiddleware(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}

	expectedHash := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders := r.Header.Values("Authorization")
		if len(authHeaders) != 1 {
			writeUnauthorized(w)
			return
		}
		provided, ok := strings.CutPrefix(authHeaders[0], bearerPrefix)
		if !ok || provided == "" {
			writeUnauthorized(w)
			return
		}
		providedHash := sha256.Sum256([]byte(provided))
		if subtle.ConstantTimeCompare(providedHash[:], expectedHash[:]) != 1 {
			writeUnauthorized(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(unauthorizedJSONError))
}
