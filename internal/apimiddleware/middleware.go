// Package apimiddleware is PayLedger's HTTP hardening layer
// (Day 7): API-key authentication, request IDs, structured errors
// and per-key rate limiting, as composable net/http middleware
// with no dependencies beyond the standard library.
//
// Chain order in Config.Wrap is deliberate:
//
//	RequestID → SecurityHeaders → RequireAPIKey → RateLimit → handlers
//
// Request IDs come first so every later refusal (401, 429, routing
// 404/405) still carries one. Auth runs before rate limiting so
// the limiter can key on the authenticated label rather than a
// spoofable address; unauthenticated dev mode falls back to the
// client IP. The health endpoint bypasses auth and rate limiting
// but still gets a request ID and security headers.
package apimiddleware

import "net/http"

// SecurityHeaders sets conservative headers for a JSON money API:
// responses are never sniffed as another content type, never
// cached by intermediaries, and never framed or scripted. The API
// serves no HTML, so a deny-all CSP costs nothing.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// Wrap assembles the full hardening chain around next from a
// validated Config. Each call creates a fresh rate limiter, so
// one Wrap per server. In unauthenticated dev mode the auth layer
// is absent entirely (not present-but-permissive); with
// RateLimitRPS == 0 the limiter is absent too.
func (c Config) Wrap(next http.Handler) http.Handler {
	handler := next
	if c.RateLimitRPS > 0 {
		limiter, err := NewLimiter(c.RateLimitRPS, c.RateLimitBurst)
		if err != nil {
			// LoadConfig already validated these values; reaching
			// here means a hand-built Config, which is a bug.
			panic("apimiddleware: invalid rate limit in Config: " + err.Error())
		}
		handler = RateLimit(limiter, handler)
	}
	if c.AuthEnabled() {
		handler = RequireAPIKey(c.Keys, handler)
	}
	handler = SecurityHeaders(handler)
	handler = RequestID(handler)
	return handler
}
