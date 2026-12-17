package middleware

import (
	"log/slog"
	"net/http"
	"runtime/debug"
)

// Recovery recovers from panics in downstream HTTP handlers and logs structured errors.
func Recovery(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					if logger != nil {
						logger.Error("http_panic_recovered",
							"panic", rec,
							"path", r.URL.Path,
							"request_id", RequestIDFromContext(r.Context()),
							"stack", string(debug.Stack()),
						)
					}
					writeJSONError(w, http.StatusInternalServerError, "internal_error", "an unexpected internal error occurred")
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}
