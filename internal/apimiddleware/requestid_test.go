package apimiddleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serveRequestID(inbound string) (header, fromContext string) {
	handler := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fromContext = RequestIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest("GET", "/v1/accounts", nil)
	if inbound != "" {
		req.Header.Set(HeaderRequestID, inbound)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Header().Get(HeaderRequestID), fromContext
}

func TestRequestIDHonoursValidInbound(t *testing.T) {
	for _, id := range []string{
		"client-req-1234",
		"550e8400-e29b-41d4-a716-446655440000", // UUID
		"trace_01.abc-DEF",
		strings.Repeat("a", 128),
	} {
		header, ctx := serveRequestID(id)
		if header != id || ctx != id {
			t.Fatalf("inbound %q: header=%q ctx=%q", id, header, ctx)
		}
	}
}

func TestRequestIDReplacesMalformed(t *testing.T) {
	for _, id := range []string{
		"",
		"short",
		"has spaces in it",
		"slash/es/inside",
		"new\nline-injection",
		"quote\"and'apostrophe",
		strings.Repeat("a", 129),
		"üñïcode-request-id",
	} {
		header, ctx := serveRequestID(id)
		if header == id || !ValidRequestID(header) || ctx != header {
			t.Fatalf("inbound %q: header=%q ctx=%q, want a fresh valid ID", id, header, ctx)
		}
		if !strings.HasPrefix(header, "req_") {
			t.Fatalf("generated ID %q lacks req_ prefix", header)
		}
	}
}

func TestGeneratedRequestIDsAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := NewRequestID()
		if seen[id] {
			t.Fatalf("duplicate generated ID %q", id)
		}
		seen[id] = true
	}
}
