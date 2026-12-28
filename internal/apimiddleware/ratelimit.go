package apimiddleware

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Limiter is a per-identity token bucket: each identity (an API
// key label, or a client IP when unauthenticated) gets a bucket
// of Burst tokens refilling at RPS tokens per second; a request
// spends one token or is refused with 429 and Retry-After.
//
// The state is in-memory and per-process. That is a deliberate
// Day 7 scope: it stops one runaway or abusive client from
// starving the ledger, with no new infrastructure. Behind N
// replicas the effective limit is N times the configured one —
// documented in docs/api-hardening.md, and the reason a shared
// limiter belongs with multi-tenancy (Day 25), not here.
type Limiter struct {
	rps   float64
	burst int
	now   func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	tokens   float64
	lastSeen time.Time
}

// Above this many identities, Allow opportunistically sweeps
// buckets that are full again and long idle, so a flood of
// distinct IPs cannot grow the map without bound.
const (
	sweepThreshold = 4096
	sweepIdleAfter = 10 * time.Minute
)

// NewLimiter validates the rate: rps must be positive and finite,
// burst at least 1. (Disabling rate limiting is a config decision
// that skips the middleware; a zero-rate limiter that refuses
// everything would be a footgun, not a mode.)
func NewLimiter(rps float64, burst int) (*Limiter, error) {
	if rps <= 0 || math.IsNaN(rps) || math.IsInf(rps, 0) {
		return nil, fmt.Errorf("rate limit rps must be a positive number, got %v", rps)
	}
	if burst < 1 {
		return nil, fmt.Errorf("rate limit burst must be at least 1, got %d", burst)
	}
	return &Limiter{rps: rps, burst: burst, now: time.Now, buckets: map[string]*bucket{}}, nil
}

// Allow spends one token for identity if available. It reports the
// tokens remaining after the spend (for X-RateLimit-Remaining)
// and, when refused, how long until one token is available.
func (l *Limiter) Allow(identity string) (allowed bool, remaining int, retryAfter time.Duration) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.buckets) > sweepThreshold {
		l.sweepLocked(now)
	}
	b, ok := l.buckets[identity]
	if !ok {
		b = &bucket{tokens: float64(l.burst), lastSeen: now}
		l.buckets[identity] = b
	}
	// Lazy refill: tokens accrue with elapsed time, capped at the
	// burst size, so an idle client cannot bank an unbounded burst.
	if elapsed := now.Sub(b.lastSeen).Seconds(); elapsed > 0 {
		b.tokens = math.Min(float64(l.burst), b.tokens+elapsed*l.rps)
	}
	b.lastSeen = now

	if b.tokens >= 1 {
		b.tokens--
		return true, int(math.Floor(b.tokens)), 0
	}
	wait := time.Duration(math.Ceil((1-b.tokens)/l.rps*1000)) * time.Millisecond
	if wait < time.Second {
		wait = time.Second // Retry-After is whole seconds; never promise 0.
	}
	return false, 0, wait
}

func (l *Limiter) sweepLocked(now time.Time) {
	for id, b := range l.buckets {
		refilled := math.Min(float64(l.burst), b.tokens+now.Sub(b.lastSeen).Seconds()*l.rps)
		if refilled >= float64(l.burst) && now.Sub(b.lastSeen) > sweepIdleAfter {
			delete(l.buckets, id)
		}
	}
}

// resetSeconds is when this identity's bucket would be full again,
// as a Unix timestamp for X-RateLimit-Reset. It re-reads the
// bucket under lock; a vanished bucket (swept) resets to now.
func (l *Limiter) resetUnix(identity string) int64 {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[identity]
	if !ok {
		return now.Unix()
	}
	tokens := math.Min(float64(l.burst), b.tokens+now.Sub(b.lastSeen).Seconds()*l.rps)
	if tokens >= float64(l.burst) {
		return now.Unix()
	}
	return now.Add(time.Duration((float64(l.burst) - tokens) / l.rps * float64(time.Second))).Unix()
}

// clientIP is the rate-limit fallback identity. Only RemoteAddr is
// trusted: X-Forwarded-For is client-controlled unless a known
// proxy overwrites it, and honouring it blindly would let one
// client mint unlimited identities. Behind a proxy, authenticated
// traffic is limited per key anyway; the IP fallback only governs
// unauthenticated dev mode.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// RateLimit refuses requests over the caller's token bucket with
// 429, Retry-After and a structured rate_limited error. The health
// endpoint is exempt: a probe must never be throttled into
// reporting a healthy process dead. Limit headers are set on
// allowed responses too, so well-behaved clients can self-pace
// before they ever see a 429.
func RateLimit(l *Limiter, next http.Handler) http.Handler {
	if l == nil {
		panic("apimiddleware: RateLimit needs a Limiter")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == HealthPath {
			next.ServeHTTP(w, r)
			return
		}
		identity := IdentityFromContext(r.Context())
		if identity == "" {
			identity = "ip:" + clientIP(r)
		}
		allowed, remaining, retryAfter := l.Allow(identity)
		w.Header().Set("X-RateLimit-Limit", strconv.Itoa(l.burst))
		w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(l.resetUnix(identity), 10))
		if !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(retryAfter.Seconds()))))
			WriteError(w, r, http.StatusTooManyRequests, CodeRateLimited,
				"rate limit exceeded; retry after the Retry-After interval")
			return
		}
		next.ServeHTTP(w, r)
	})
}
