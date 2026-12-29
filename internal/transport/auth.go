package transport

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
)

const (
	bearerScheme          = "Bearer"
	unauthorizedJSONError = "{\"error\":\"unauthorized\"}\n"
)

// BearerAuthMiddleware validates RFC 9110 case-insensitive "Bearer" tokens
// via constant-time SHA-256 digest comparison and rejects duplicate Authorization
// headers. When token is empty, requests pass through directly.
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
		provided, ok := extractBearerToken(authHeaders[0])
		if !ok {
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

// extractBearerToken matches an RFC 9110 case-insensitive "Bearer" scheme
// followed by a single ASCII space and a non-empty token.
func extractBearerToken(header string) (string, bool) {
	const schemeLen = len(bearerScheme)
	if len(header) <= schemeLen+1 || header[schemeLen] != ' ' || !strings.EqualFold(header[:schemeLen], bearerScheme) {
		return "", false
	}
	return header[schemeLen+1:], true
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(unauthorizedJSONError))
}
