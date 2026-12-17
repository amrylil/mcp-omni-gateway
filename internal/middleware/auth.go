package middleware

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

// BearerAuth validates Authorization Bearer tokens using constant-time comparison.
func BearerAuth(expectedToken string) func(http.Handler) http.Handler {
	expected := []byte(expectedToken)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
			if !strings.HasPrefix(authHeader, "Bearer ") {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "Authorization Bearer token is required")
				return
			}
			token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
			if subtle.ConstantTimeCompare([]byte(token), expected) != 1 {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid Bearer token")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
