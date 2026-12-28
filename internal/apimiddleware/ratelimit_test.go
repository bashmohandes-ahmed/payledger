package apimiddleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeClock lets refill behaviour be tested without sleeping.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestLimiterBurstRefillAndRetryAfter(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	limiter, err := NewLimiter(2, 3) // 2 rps, burst 3
	if err != nil {
		t.Fatal(err)
	}
	limiter.now = clock.now

	for i, wantRemaining := range []int{2, 1, 0} {
		allowed, remaining, _ := limiter.Allow("key:checkout")
		if !allowed || remaining != wantRemaining {
			t.Fatalf("request %d: allowed=%v remaining=%d want %d", i+1, allowed, remaining, wantRemaining)
		}
	}
	allowed, _, retry := limiter.Allow("key:checkout")
	if allowed {
		t.Fatal("fourth request inside burst should be refused")
	}
	if retry < time.Second {
		t.Fatalf("retryAfter = %v, want at least 1s", retry)
	}

	// Half a second at 2 rps earns exactly one token.
	clock.advance(500 * time.Millisecond)
	if allowed, _, _ := limiter.Allow("key:checkout"); !allowed {
		t.Fatal("request after refill should be allowed")
	}
	if allowed, _, _ := limiter.Allow("key:checkout"); allowed {
		t.Fatal("only one token should have refilled")
	}

	// A long idle refills to the burst cap, never beyond it.
	clock.advance(time.Hour)
	for i := 0; i < 3; i++ {
		if allowed, _, _ := limiter.Allow("key:checkout"); !allowed {
			t.Fatalf("idle-refilled request %d refused", i+1)
		}
	}
	if allowed, _, _ := limiter.Allow("key:checkout"); allowed {
		t.Fatal("bucket banked more than the burst cap")
	}

	// Identities are independent buckets.
	if allowed, _, _ := limiter.Allow("key:billing"); !allowed {
		t.Fatal("a different key should have its own bucket")
	}
}

func TestLimiterValidation(t *testing.T) {
	for _, tc := range []struct {
		rps   float64
		burst int
	}{{0, 1}, {-1, 1}, {10, 0}, {10, -2}} {
		if _, err := NewLimiter(tc.rps, tc.burst); err == nil {
			t.Fatalf("NewLimiter(%v, %d): expected error", tc.rps, tc.burst)
		}
	}
}

// Exactly burst-many of many concurrent requests get through:
// the bucket must not over-issue under contention (race detector).
func TestLimiterConcurrentAllow(t *testing.T) {
	limiter, err := NewLimiter(0.001, 50) // negligible refill during the test
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _, _ := limiter.Allow("key:hot"); ok {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed != 50 {
		t.Fatalf("allowed = %d, want exactly the burst of 50", allowed)
	}
}

func TestRateLimitMiddleware429AndHeaders(t *testing.T) {
	limiter, err := NewLimiter(1, 2)
	if err != nil {
		t.Fatal(err)
	}
	handler := RequestID(RateLimit(limiter, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})))

	call := func(path, remoteAddr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = remoteAddr
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Unauthenticated: identity falls back to client IP.
	if rec := call("/v1/accounts", "203.0.113.7:5000"); rec.Code != 200 ||
		rec.Header().Get("X-RateLimit-Limit") != "2" ||
		rec.Header().Get("X-RateLimit-Remaining") != "1" ||
		rec.Header().Get("X-RateLimit-Reset") == "" {
		t.Fatalf("first: code=%d headers=%v", rec.Code, rec.Header())
	}
	if rec := call("/v1/accounts", "203.0.113.7:5001"); rec.Code != 200 {
		t.Fatalf("second (same IP, other port): code=%d", rec.Code)
	}
	rec := call("/v1/accounts", "203.0.113.7:5002")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" || rec.Header().Get("Retry-After") == "0" {
		t.Fatalf("Retry-After = %q", rec.Header().Get("Retry-After"))
	}
	var body ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil ||
		body.Error.Code != CodeRateLimited || body.Error.RequestID == "" {
		t.Fatalf("429 body = %s err=%v", rec.Body.String(), err)
	}

	// A different IP has its own bucket; health is never limited.
	if rec := call("/v1/accounts", "203.0.113.8:5000"); rec.Code != 200 {
		t.Fatalf("other IP: code=%d", rec.Code)
	}
	for i := 0; i < 5; i++ {
		if rec := call(HealthPath, "203.0.113.7:5000"); rec.Code != 200 {
			t.Fatalf("health call %d: code=%d", i, rec.Code)
		}
	}
}
