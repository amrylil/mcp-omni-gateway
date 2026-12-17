package middleware

import (
	"net/http"
	"strings"

	"github.com/amrylil/mcp-omni-gateway/internal/security"
)

const (
	HeaderSenderPhone = "X-Sender-Phone"
	HeaderRequestID   = "X-Request-ID"
)

// ContextExtractor extracts and normalizes the sender phone & role per request
// and injects them into r.Context() for stateless Streamable HTTP execution.
func ContextExtractor(guard *security.RoleGuard) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawPhone := strings.TrimSpace(r.Header.Get(HeaderSenderPhone))
			normalized := security.NormalizePhone(rawPhone)
			if normalized == "" {
				writeJSONError(w, http.StatusBadRequest, "missing_sender_phone", "Header X-Sender-Phone with a valid phone number is required")
				return
			}

			reqID := RequestIDFromContext(r.Context())
			if reqID == "" {
				reqID = strings.TrimSpace(r.Header.Get(HeaderRequestID))
			}

			actor := security.Actor{
				Phone:     normalized,
				RawPhone:  rawPhone,
				Role:      guard.ResolveRole(normalized),
				RequestID: reqID,
			}

			ctx := security.WithActor(r.Context(), actor)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
