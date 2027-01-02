package payledger

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(url string, sleeps *[]time.Duration) *Client {
	c := New(url, WithAPIKey("test-key"),
		WithRetryPolicy(RetryPolicy{MaxAttempts: 3,
			BaseDelay: time.Millisecond, MaxDelay: time.Second}))
	c.jitter = func(time.Duration) time.Duration { return 0 }
	c.sleep = func(_ context.Context, d time.Duration) error {
		if sleeps != nil {
			*sleeps = append(*sleeps, d)
		}
		return nil
	}
	return c
}

func TestTransferRetriesWithSameIdempotencyKey(t *testing.T) {
	var calls atomic.Int32
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var req PostTransactionRequest
			_ = json.Unmarshal(body, &req)
			keys = append(keys, req.IdempotencyKey)
			if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
				t.Errorf("auth header = %q", got)
			}
			if calls.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(
					`{"error":{"code":"unavailable","message":"retry","request_id":"r1"}}`))
				return
			}
			if len(req.Entries) != 2 || req.Entries[0].Amount != -500 ||
				req.Entries[1].Amount != 500 {
				t.Errorf("entries = %+v", req.Entries)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"tx_1","duplicate":false}`))
		}))
	defer srv.Close()

	out, err := testClient(srv.URL, nil).Transfer(
		context.Background(), "pay-42", "EUR", "alice", "bob", 500)
	if err != nil {
		t.Fatal(err)
	}
	if out.ID != "tx_1" || calls.Load() != 3 {
		t.Fatalf("out=%+v calls=%d", out, calls.Load())
	}
	for _, k := range keys {
		if k != "pay-42" {
			t.Fatalf("idempotency key changed across retries: %v", keys)
		}
	}
}

func TestGeneratedKeyIsStableAcrossRetries(t *testing.T) {
	var calls atomic.Int32
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			var req PostTransactionRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			keys = append(keys, req.IdempotencyKey)
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"tx_2","duplicate":true}`))
		}))
	defer srv.Close()

	out, err := testClient(srv.URL, nil).Transfer(
		context.Background(), "", "EUR", "a", "b", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Duplicate || len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("out=%+v keys=%v", out, keys)
	}
}

func TestDomainErrorNotRetriedAndCodeExposed(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":{"code":"unbalanced_entries",` +
				`"message":"entries do not balance","request_id":"req_9"}}`))
		}))
	defer srv.Close()

	_, err := testClient(srv.URL, nil).Transfer(
		context.Background(), "k", "EUR", "a", "b", 1)
	if calls.Load() != 1 {
		t.Fatalf("422 retried: calls=%d", calls.Load())
	}
	if !IsCode(err, "unbalanced_entries") {
		t.Fatalf("err = %v", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.RequestID != "req_9" ||
		apiErr.Status != 422 {
		t.Fatalf("apiErr = %+v", apiErr)
	}
}

func TestOpenAccountNeverRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
	defer srv.Close()

	_, err := testClient(srv.URL, nil).OpenAccount(
		context.Background(), "alice", "EUR")
	if err == nil || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d, want 1 attempt", err, calls.Load())
	}
}

func TestRetryAfterWinsOverBackoff(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = w.Write([]byte(`{"account":"alice","currency":"EUR",` +
				`"balance_minor":7,"posted_minor":7,"held_minor":0,` +
				`"available_minor":7}`))
		}))
	defer srv.Close()

	var sleeps []time.Duration
	bal, err := testClient(srv.URL, &sleeps).Balance(
		context.Background(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if bal.AvailableMinor != 7 || len(sleeps) != 1 ||
		sleeps[0] != time.Second { // 2s Retry-After capped at MaxDelay 1s
		t.Fatalf("bal=%+v sleeps=%v", bal, sleeps)
	}
}

func TestContextCancelStopsRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	c := testClient(srv.URL, nil)
	c.sleep = func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	}
	_, err := c.Balance(ctx, "alice")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestHoldLifecycleAndEscaping(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.Method+" "+r.URL.EscapedPath())
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"hold_1","account":"a",` +
				`"destination":"b","amount_minor":900,` +
				`"captured_amount_minor":0,"currency":"EUR",` +
				`"state":"active","created_at":"2027-01-02T00:00:00Z",` +
				`"duplicate":false}`))
		}))
	defer srv.Close()

	c := testClient(srv.URL, nil)
	hold, err := c.ReserveHold(context.Background(), ReserveHoldRequest{
		Account: "a", Destination: "b", AmountMinor: 900})
	if err != nil || hold.State != "active" {
		t.Fatalf("hold=%+v err=%v", hold, err)
	}
	if _, err := c.CaptureHold(context.Background(), "hold/1",
		CaptureHoldRequest{AmountMinor: 400}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(paths[1], "/v1/holds/hold%2F1/capture") {
		t.Fatalf("paths = %v", paths)
	}
}

func TestIdempotencyKeysAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		k := NewIdempotencyKey()
		if len(k) != 32 || seen[k] {
			t.Fatalf("bad/duplicate key %q", k)
		}
		seen[k] = true
	}
}
