package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/apimiddleware"
	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

const hardeningTestKey = "e2e-test-key-0123456789abcdef0123"

// End to end through the exact handler main() serves: health open,
// API key required elsewhere, structured errors with stable codes
// and request IDs, routing failures in the same shape.
func TestHardenedHandlerEndToEnd(t *testing.T) {
	cfg, err := apimiddleware.LoadConfig(envOf(map[string]string{
		apimiddleware.EnvAPIKeys: "checkout:" + hardeningTestKey,
	}))
	if err != nil {
		t.Fatal(err)
	}
	handler := newHandler(journalService{l: ledger.New()}, cfg)

	call := func(method, path, body, key string) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set(apimiddleware.HeaderRequestID, "e2e-request-0001")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: bad JSON %q: %v", method, path, rec.Body.String(), err)
		}
		if rec.Header().Get(apimiddleware.HeaderRequestID) != "e2e-request-0001" {
			t.Fatalf("%s %s: request ID not echoed, headers %v", method, path, rec.Header())
		}
		return rec, out
	}
	errCode := func(out map[string]any) (string, string) {
		t.Helper()
		detail, ok := out["error"].(map[string]any)
		if !ok {
			t.Fatalf("error body shape = %+v", out)
		}
		code, _ := detail["code"].(string)
		reqID, _ := detail["request_id"].(string)
		if detail["message"] == "" || reqID != "e2e-request-0001" {
			t.Fatalf("error detail = %+v", detail)
		}
		return code, reqID
	}

	// Health is open without a key.
	if rec, out := call("GET", "/healthz", "", ""); rec.Code != 200 || out["status"] != "ok" {
		t.Fatalf("health: %d %+v", rec.Code, out)
	}
	// Everything else needs the key.
	rec, out := call("POST", "/v1/accounts", `{"id":"alice","currency":"EUR"}`, "")
	if rec.Code != 401 {
		t.Fatalf("unauthenticated create: %d %+v", rec.Code, out)
	}
	if code, _ := errCode(out); code != "unauthorized" {
		t.Fatalf("unauthenticated code = %q", code)
	}
	if rec, _ := call("POST", "/v1/accounts", `{"id":"alice","currency":"EUR"}`, hardeningTestKey); rec.Code != 201 {
		t.Fatalf("authenticated create: %d", rec.Code)
	}

	// Domain errors: stable code, sentinel message, no wrapped detail.
	rec, out = call("GET", "/v1/accounts/ghost/balance", "", hardeningTestKey)
	if rec.Code != 404 {
		t.Fatalf("unknown account: %d %+v", rec.Code, out)
	}
	if code, _ := errCode(out); code != "unknown_account" {
		t.Fatalf("unknown account code = %q", code)
	}
	if strings.Contains(rec.Body.String(), "ghost") {
		t.Fatalf("error leaks wrapped detail: %s", rec.Body.String())
	}
	rec, out = call("POST", "/v1/accounts", `{"id":"alice","currency":"EUR"}`, hardeningTestKey)
	if rec.Code != 409 {
		t.Fatalf("duplicate account: %d %+v", rec.Code, out)
	}
	if code, _ := errCode(out); code != "account_exists" {
		t.Fatalf("duplicate account code = %q", code)
	}

	// Malformed JSON is 400 invalid_json; missing fields are 422.
	rec, out = call("POST", "/v1/accounts", `{"id":`, hardeningTestKey)
	if rec.Code != 400 {
		t.Fatalf("malformed JSON: %d %+v", rec.Code, out)
	}
	if code, _ := errCode(out); code != "invalid_json" {
		t.Fatalf("malformed JSON code = %q", code)
	}
	rec, out = call("POST", "/v1/accounts", `{"id":"bob"}`, hardeningTestKey)
	if rec.Code != 422 {
		t.Fatalf("missing currency: %d %+v", rec.Code, out)
	}
	if code, _ := errCode(out); code != "validation_failed" {
		t.Fatalf("missing currency code = %q", code)
	}
	// Trailing data after the object is rejected too.
	if rec, _ := call("POST", "/v1/accounts",
		`{"id":"bob","currency":"EUR"} {"id":"mallory"}`, hardeningTestKey); rec.Code != 400 {
		t.Fatalf("trailing JSON: %d", rec.Code)
	}

	// Routing failures use the same structured shape.
	rec, out = call("GET", "/v1/nope", "", hardeningTestKey)
	if rec.Code != 404 {
		t.Fatalf("unknown route: %d %+v", rec.Code, out)
	}
	if code, _ := errCode(out); code != "not_found" {
		t.Fatalf("unknown route code = %q", code)
	}
	rec, out = call("DELETE", "/v1/accounts", "", hardeningTestKey)
	if rec.Code != 405 || rec.Header().Get("Allow") != "POST" {
		t.Fatalf("wrong method: %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	if code, _ := errCode(out); code != "method_not_allowed" {
		t.Fatalf("wrong method code = %q", code)
	}
}

// failingService returns an internal error full of detail that
// must never reach the client.
type failingService struct{ ledgerService }

func (failingService) Balances(context.Context, string) (ledger.AccountBalances, error) {
	return ledger.AccountBalances{}, errors.New("pgx: dial 10.0.0.5:5432 password=hunter2 connection refused")
}

func TestInternalErrorDoesNotLeak(t *testing.T) {
	cfg, err := apimiddleware.LoadConfig(envOf(map[string]string{
		apimiddleware.EnvAllowUnauthenticated: "1",
		apimiddleware.EnvRateLimitRPS:         "0",
	}))
	if err != nil {
		t.Fatal(err)
	}
	handler := newHandler(failingService{}, cfg)
	req := httptest.NewRequest("GET", "/v1/accounts/alice/balance", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != 500 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	for _, leak := range []string{"pgx", "10.0.0.5", "hunter2", "connection refused"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Fatalf("500 leaks %q: %s", leak, rec.Body.String())
		}
	}
	var body apimiddleware.ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil ||
		body.Error.Code != apimiddleware.CodeInternal || body.Error.Message != "internal error" ||
		body.Error.RequestID == "" {
		t.Fatalf("500 body = %s err=%v", rec.Body.String(), err)
	}
}

// An oversized body is refused with 413 before JSON parsing.
func TestOversizedBodyRefused(t *testing.T) {
	cfg, err := apimiddleware.LoadConfig(envOf(map[string]string{
		apimiddleware.EnvAllowUnauthenticated: "1",
		apimiddleware.EnvRateLimitRPS:         "0",
	}))
	if err != nil {
		t.Fatal(err)
	}
	handler := newHandler(journalService{l: ledger.New()}, cfg)
	big := `{"id":"` + strings.Repeat("a", maxRequestBody) + `","currency":"EUR"}`
	req := httptest.NewRequest("POST", "/v1/accounts", strings.NewReader(big))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body apimiddleware.ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil ||
		body.Error.Code != apimiddleware.CodeRequestTooLarge {
		t.Fatalf("413 body = %s err=%v", rec.Body.String(), err)
	}
}
