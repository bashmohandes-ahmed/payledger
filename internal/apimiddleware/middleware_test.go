package apimiddleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The assembled chain: health open, everything else keyed, limits
// per key, request IDs and security headers on every response.
func TestConfigWrapChain(t *testing.T) {
	cfg, err := LoadConfig(envOf(map[string]string{
		EnvAPIKeys:        "checkout:" + testKeyCheckout + ",billing:" + testKeyBilling,
		EnvRateLimitRPS:   "0.001", // refill is negligible during the test
		EnvRateLimitBurst: "2",
	}))
	if err != nil {
		t.Fatal(err)
	}
	handler := cfg.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}))

	call := func(path, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		if key != "" {
			req.Header.Set("X-API-Key", key)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Health: open, unthrottled, still identified and hardened.
	for i := 0; i < 3; i++ {
		rec := call(HealthPath, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("health %d: %d", i, rec.Code)
		}
		if rec.Header().Get(HeaderRequestID) == "" ||
			rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
			rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("health headers = %v", rec.Header())
		}
	}

	// No key: 401 before rate limiting, so it costs no tokens.
	if rec := call("/v1/accounts", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no key: %d", rec.Code)
	}

	// Checkout spends its burst of 2, then 429s; billing is unaffected.
	for i := 0; i < 2; i++ {
		if rec := call("/v1/accounts", testKeyCheckout); rec.Code != http.StatusOK {
			t.Fatalf("checkout %d: %d", i, rec.Code)
		}
	}
	if rec := call("/v1/accounts", testKeyCheckout); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("checkout over burst: %d", rec.Code)
	}
	if rec := call("/v1/accounts", testKeyBilling); rec.Code != http.StatusOK {
		t.Fatalf("billing should have its own bucket: %d", rec.Code)
	}
}

// Dev mode chain: no auth layer, rate limiting falls back to IP.
func TestConfigWrapDevMode(t *testing.T) {
	cfg, err := LoadConfig(envOf(map[string]string{
		EnvAllowUnauthenticated: "1",
		EnvRateLimitRPS:         "0.001",
		EnvRateLimitBurst:       "1",
	}))
	if err != nil {
		t.Fatal(err)
	}
	handler := cfg.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}))
	call := func(remoteAddr string) int {
		req := httptest.NewRequest("GET", "/v1/accounts", nil)
		req.RemoteAddr = remoteAddr
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := call("198.51.100.1:1000"); code != http.StatusOK {
		t.Fatalf("first dev request: %d", code)
	}
	if code := call("198.51.100.1:1001"); code != http.StatusTooManyRequests {
		t.Fatalf("second dev request same IP: %d", code)
	}
	if code := call("198.51.100.2:1000"); code != http.StatusOK {
		t.Fatalf("other IP: %d", code)
	}
}
