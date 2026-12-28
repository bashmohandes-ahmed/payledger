package apimiddleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	testKeyCheckout = "checkout-test-key-0123456789abcdef"
	testKeyBilling  = "billing-test-key-fedcba9876543210"
)

func mustParseKeys(t *testing.T, raw string) *KeyStore {
	t.Helper()
	store, err := ParseAPIKeys(raw)
	if err != nil {
		t.Fatalf("ParseAPIKeys(%q): %v", raw, err)
	}
	return store
}

func TestParseAPIKeysLabelledAndBare(t *testing.T) {
	store := mustParseKeys(t, "checkout:"+testKeyCheckout+", "+testKeyBilling)
	if store.Len() != 2 {
		t.Fatalf("Len = %d", store.Len())
	}
	if labels := store.Labels(); labels[0] != "checkout" || labels[1] != "key-2" {
		t.Fatalf("labels = %v", labels)
	}
	if label, ok := store.Authenticate(testKeyCheckout); !ok || label != "checkout" {
		t.Fatalf("checkout key: label=%q ok=%v", label, ok)
	}
	if label, ok := store.Authenticate(testKeyBilling); !ok || label != "key-2" {
		t.Fatalf("bare key: label=%q ok=%v", label, ok)
	}
	if _, ok := store.Authenticate("wrong-key-that-is-long-enough"); ok {
		t.Fatal("wrong key authenticated")
	}
	if _, ok := store.Authenticate(""); ok {
		t.Fatal("empty key authenticated")
	}
	// A key may contain colons after its label.
	colon := mustParseKeys(t, "svc:part-one:part-two-0123456789")
	if _, ok := colon.Authenticate("part-one:part-two-0123456789"); !ok {
		t.Fatal("colon-containing key did not authenticate")
	}
}

func TestParseAPIKeysRejectsBadConfigWithoutLeakingKeys(t *testing.T) {
	secret := "super-secret-key-material-0123456789"
	cases := map[string]string{
		"empty entry":     "checkout:" + secret + ",",
		"short key":       "checkout:short",
		"bad label":       "bad label!:" + secret,
		"duplicate label": "checkout:" + secret + ",checkout:" + testKeyBilling,
		"duplicate key":   "checkout:" + secret + ",billing:" + secret,
	}
	for name, raw := range cases {
		_, err := ParseAPIKeys(raw)
		if err == nil {
			t.Fatalf("%s: expected error", name)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), testKeyBilling) {
			t.Fatalf("%s: error leaks key material: %v", name, err)
		}
	}
}

func authHandler(store *KeyStore) (http.Handler, *string) {
	seenLabel := new(string)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seenLabel = KeyLabelFromContext(r.Context())
		if IdentityFromContext(r.Context()) != "key:"+*seenLabel && r.URL.Path != HealthPath {
			*seenLabel = "identity-mismatch"
		}
		WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return RequestID(RequireAPIKey(store, next)), seenLabel
}

func TestRequireAPIKeyAcceptsBearerAndHeader(t *testing.T) {
	store := mustParseKeys(t, "checkout:"+testKeyCheckout)
	handler, seen := authHandler(store)

	for name, set := range map[string]func(*http.Request){
		"bearer":           func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testKeyCheckout) },
		"bearer lowercase": func(r *http.Request) { r.Header.Set("Authorization", "bearer "+testKeyCheckout) },
		"x-api-key":        func(r *http.Request) { r.Header.Set("X-API-Key", testKeyCheckout) },
		"both same": func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+testKeyCheckout)
			r.Header.Set("X-API-Key", testKeyCheckout)
		},
	} {
		req := httptest.NewRequest("GET", "/v1/accounts/alice/balance", nil)
		set(req)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || *seen != "checkout" {
			t.Fatalf("%s: status=%d label=%q body=%s", name, rec.Code, *seen, rec.Body.String())
		}
	}
}

func TestRequireAPIKeyRejectsWithStructured401(t *testing.T) {
	store := mustParseKeys(t, "checkout:"+testKeyCheckout)
	handler, _ := authHandler(store)

	cases := map[string]func(*http.Request){
		"missing":      func(r *http.Request) {},
		"wrong key":    func(r *http.Request) { r.Header.Set("X-API-Key", "wrong-key-that-is-long-enough") },
		"wrong scheme": func(r *http.Request) { r.Header.Set("Authorization", "Basic "+testKeyCheckout) },
		"ambiguous": func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+testKeyCheckout)
			r.Header.Set("X-API-Key", testKeyBilling)
		},
	}
	for name, set := range cases {
		req := httptest.NewRequest("POST", "/v1/transactions", nil)
		req.Header.Set(HeaderRequestID, "auth-test-request-1")
		set(req)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status=%d body=%s", name, rec.Code, rec.Body.String())
		}
		var body ErrorBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: bad JSON: %v", name, err)
		}
		if body.Error.Code != CodeUnauthorized || body.Error.RequestID != "auth-test-request-1" {
			t.Fatalf("%s: body=%+v", name, body.Error)
		}
		if rec.Header().Get("WWW-Authenticate") == "" {
			t.Fatalf("%s: missing WWW-Authenticate", name)
		}
		if strings.Contains(rec.Body.String(), testKeyCheckout) {
			t.Fatalf("%s: response echoes key material", name)
		}
	}
}

func TestHealthEndpointStaysOpen(t *testing.T) {
	store := mustParseKeys(t, "checkout:"+testKeyCheckout)
	handler, _ := authHandler(store)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", HealthPath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get(HeaderRequestID) == "" {
		t.Fatal("health response has no request ID")
	}
}

func TestRequireAPIKeyPanicsOnEmptyStore(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic for nil store")
		}
	}()
	RequireAPIKey(nil, http.NotFoundHandler())
}
