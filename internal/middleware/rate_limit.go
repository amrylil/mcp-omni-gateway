package middleware

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/amrylil/mcp-omni-gateway/internal/security"
)

type rateBucket struct {
	count   int
	resetAt time.Time
}

// RateLimit enforces a lightweight per-minute request quota keyed by X-Sender-Phone or client IP.
func RateLimit(requestsPerMinute int) func(http.Handler) http.Handler {
	if requestsPerMinute <= 0 {
		return func(next http.Handler) http.Handler { return next }
	}

	var mu sync.Mutex
	buckets := make(map[string]*rateBucket)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := security.NormalizePhone(r.Header.Get(HeaderSenderPhone))
			if key == "" {
				host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
				if err != nil {
					key = r.RemoteAddr
				} else {
					key = host
				}
			}

			now := time.Now()
			mu.Lock()
			b, ok := buckets[key]
			if !ok || now.After(b.resetAt) {
				b = &rateBucket{count: 0, resetAt: now.Add(time.Minute)}
				buckets[key] = b
			}
			b.count++
			allowed := b.count <= requestsPerMinute
			mu.Unlock()

			if !allowed {
				w.Header().Set("Retry-After", "60")
				writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests. Please wait 1 minute before retrying.")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
