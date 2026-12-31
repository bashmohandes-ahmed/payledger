package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/outbox"
)

// fakeClock is the dispatcher's injected time source: retry timing
// assertions are exact, never sleep-based.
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

type dispatcherFixture struct {
	store      *MemoryStore
	clock      *fakeClock
	dispatcher *Dispatcher
}

func newFixture(t *testing.T, cfg Config) *dispatcherFixture {
	t.Helper()
	clock := &fakeClock{t: deliveryBase}
	if cfg.Now == nil {
		cfg.Now = clock.now
	}
	if cfg.Backoff.Base == 0 {
		// Deterministic schedule: 10s, 20s, 40s, … no jitter.
		cfg.Backoff = outbox.Backoff{Base: 10 * time.Second, Max: 5 * time.Minute}
	}
	store := NewMemoryStore()
	dispatcher, err := NewDispatcher(store, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &dispatcherFixture{store: store, clock: clock, dispatcher: dispatcher}
}

func (f *dispatcherFixture) register(t *testing.T, ep Endpoint) Endpoint {
	t.Helper()
	registered, err := f.store.RegisterEndpoint(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	return registered
}

// receiver records every request it gets, for assertions after the
// dispatcher round completes.
type receiver struct {
	mu       sync.Mutex
	bodies   [][]byte
	headers  []http.Header
	respond  func(attempt int, w http.ResponseWriter)
	attempts atomic.Int32
}

func (r *receiver) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.bodies = append(r.bodies, body)
		r.headers = append(r.headers, req.Header.Clone())
		r.mu.Unlock()
		attempt := int(r.attempts.Add(1))
		if r.respond != nil {
			r.respond(attempt, w)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (r *receiver) hits() int { return int(r.attempts.Load()) }

func endpointFor(server *httptest.Server) Endpoint {
	return Endpoint{
		ID: "checkout", URL: server.URL + "/webhooks/payledger",
		Secret: []byte("whsec_dispatcher_test"), Enabled: true,
	}
}

func TestDispatchDeliversSignedEnvelope(t *testing.T) {
	ctx := context.Background()
	rec := &receiver{}
	server := httptest.NewServer(rec.handler())
	defer server.Close()

	f := newFixture(t, Config{})
	ep := f.register(t, endpointFor(server))
	ev := testEvent("evt_1", outbox.EventTransactionPosted)

	deliveries, err := f.dispatcher.Dispatch(ctx, ev)
	if err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("Dispatch returned %d deliveries, want 1", len(deliveries))
	}
	d := deliveries[0]
	if d.Status != StatusDelivered || d.Attempt != 1 || d.LastStatusCode != http.StatusNoContent {
		t.Fatalf("delivery = %+v", d)
	}
	if rec.hits() != 1 {
		t.Fatalf("receiver hits = %d, want 1", rec.hits())
	}

	// The receiver can verify the signature over the raw body with
	// the endpoint secret — the whole point of signing.
	header := rec.headers[0].Get(HeaderName)
	if err := Verify(ep.Secret, header, rec.bodies[0], deliveryBase, 0); err != nil {
		t.Fatalf("receiver-side Verify failed: %v", err)
	}
	if got := rec.headers[0].Get(EventIDHeader); got != "evt_1" {
		t.Fatalf("%s = %q, want evt_1", EventIDHeader, got)
	}
	if got := rec.headers[0].Get(EventTypeHeader); got != string(outbox.EventTransactionPosted) {
		t.Fatalf("%s = %q", EventTypeHeader, got)
	}
	if got := rec.headers[0].Get(DeliveryIDHeader); got != d.ID {
		t.Fatalf("%s = %q, want delivery id %q", DeliveryIDHeader, got, d.ID)
	}
	var envelope outbox.Envelope
	if err := json.Unmarshal(rec.bodies[0], &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.ID != "evt_1" || envelope.Attempt != 1 {
		t.Fatalf("envelope = %+v", envelope)
	}

	// Dispatching the same event again (relay retry after a crash)
	// must not deliver twice: same delivery record, no new request.
	again, err := f.dispatcher.Dispatch(ctx, ev)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 1 || again[0].ID != d.ID || rec.hits() != 1 {
		t.Fatalf("repeat Dispatch = %+v, hits %d; want same delivery, 1 hit", again, rec.hits())
	}
}

func TestDispatchRespectsFilterAndDisabled(t *testing.T) {
	ctx := context.Background()
	rec := &receiver{}
	server := httptest.NewServer(rec.handler())
	defer server.Close()

	f := newFixture(t, Config{})
	matching := endpointFor(server)
	filteredOut := endpointFor(server)
	filteredOut.ID = "holds-only"
	filteredOut.EventTypes = []outbox.EventType{outbox.EventHoldReserved}
	disabled := endpointFor(server)
	disabled.ID = "paused"
	disabled.Enabled = false
	for _, ep := range []Endpoint{matching, filteredOut, disabled} {
		f.register(t, ep)
	}

	deliveries, err := f.dispatcher.Dispatch(ctx, testEvent("evt_1", outbox.EventTransactionPosted))
	if err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 1 || deliveries[0].EndpointID != "checkout" {
		t.Fatalf("deliveries = %+v, want only checkout", deliveries)
	}
	if rec.hits() != 1 {
		t.Fatalf("receiver hits = %d, want 1 (filter + disabled skipped)", rec.hits())
	}
	// Skipped endpoints get no delivery record at all: the log only
	// contains obligations that exist.
	log, _ := f.store.ListDeliveries(ctx, DeliveryFilter{})
	if len(log) != 1 {
		t.Fatalf("delivery log has %d records, want 1", len(log))
	}
}

func TestRetryableFailureThenSuccess(t *testing.T) {
	ctx := context.Background()
	rec := &receiver{respond: func(attempt int, w http.ResponseWriter) {
		if attempt == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}}
	server := httptest.NewServer(rec.handler())
	defer server.Close()

	f := newFixture(t, Config{})
	f.register(t, endpointFor(server))
	ev := testEvent("evt_1", outbox.EventTransactionPosted)

	deliveries, err := f.dispatcher.Dispatch(ctx, ev)
	if err != nil {
		t.Fatal(err)
	}
	d := deliveries[0]
	wantNext := deliveryBase.Add(10 * time.Second) // backoff attempt 1
	if d.Status != StatusFailed || d.Attempt != 1 || d.LastStatusCode != 500 ||
		!d.NextAttemptAt.Equal(wantNext) {
		t.Fatalf("after 500: %+v, want failed, next %s", d, wantNext)
	}

	// Not due yet: a worker tick must not hammer the receiver.
	res, err := f.dispatcher.ProcessDue(ctx)
	if err != nil || res.Claimed != 0 || rec.hits() != 1 {
		t.Fatalf("early ProcessDue = %+v, %v, hits %d", res, err, rec.hits())
	}

	f.clock.advance(10 * time.Second)
	res, err = f.dispatcher.ProcessDue(ctx)
	if err != nil || res.Delivered != 1 || rec.hits() != 2 {
		t.Fatalf("retry ProcessDue = %+v, %v, hits %d", res, err, rec.hits())
	}
	log, _ := f.store.ListDeliveries(ctx, DeliveryFilter{EventID: "evt_1"})
	if log[0].Status != StatusDelivered || log[0].Attempt != 2 || log[0].LastError != "" {
		t.Fatalf("final log record = %+v", log[0])
	}
	// The redelivery says so in the envelope, so receivers can tell
	// a retry from a first attempt without tracking it themselves.
	var envelope outbox.Envelope
	if err := json.Unmarshal(rec.bodies[1], &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Attempt != 2 {
		t.Fatalf("retry envelope attempt = %d, want 2", envelope.Attempt)
	}
}

func TestPermanentFailureGoesDeadImmediately(t *testing.T) {
	for _, code := range []int{400, 401, 404, 422} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			ctx := context.Background()
			rec := &receiver{respond: func(attempt int, w http.ResponseWriter) {
				w.WriteHeader(code)
			}}
			server := httptest.NewServer(rec.handler())
			defer server.Close()

			f := newFixture(t, Config{})
			f.register(t, endpointFor(server))
			deliveries, err := f.dispatcher.Dispatch(ctx, testEvent("evt_1", outbox.EventTransactionPosted))
			if err != nil {
				t.Fatal(err)
			}
			d := deliveries[0]
			if d.Status != StatusDead || d.Attempt != 1 || d.LastStatusCode != code {
				t.Fatalf("after %d: %+v, want dead after 1 attempt", code, d)
			}
			f.clock.advance(time.Hour)
			res, _ := f.dispatcher.ProcessDue(ctx)
			if res.Claimed != 0 || rec.hits() != 1 {
				t.Fatalf("dead delivery retried: %+v, hits %d", res, rec.hits())
			}
		})
	}
}

func TestRedirectIsNotFollowedAndGoesDead(t *testing.T) {
	ctx := context.Background()
	var targetHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/webhooks/payledger", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})
	mux.HandleFunc("/elsewhere", func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	f := newFixture(t, Config{})
	f.register(t, endpointFor(server))
	deliveries, err := f.dispatcher.Dispatch(ctx, testEvent("evt_1", outbox.EventTransactionPosted))
	if err != nil {
		t.Fatal(err)
	}
	if deliveries[0].Status != StatusDead || deliveries[0].LastStatusCode != http.StatusFound {
		t.Fatalf("redirect delivery = %+v, want dead with 302", deliveries[0])
	}
	if targetHits.Load() != 0 {
		t.Fatal("signed payload was POSTed to the redirect target")
	}
}

func TestRateLimitedHonoursRetryAfterCapped(t *testing.T) {
	cases := []struct {
		name       string
		retryAfter string
		wantDelay  time.Duration
	}{
		// Backoff alone would retry in 10s; the receiver asked for
		// 2 minutes and that floor wins.
		{"seconds honoured", "120", 2 * time.Minute},
		// A receiver asking for a day gets the 1h cap, not a day.
		{"huge value capped", "86400", time.Hour},
		// Shorter than backoff: backoff (the longer wait) applies.
		{"shorter than backoff", "1", 10 * time.Second},
		{"garbage ignored", "soon-ish", 10 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rec := &receiver{respond: func(attempt int, w http.ResponseWriter) {
				w.Header().Set("Retry-After", tc.retryAfter)
				w.WriteHeader(http.StatusTooManyRequests)
			}}
			server := httptest.NewServer(rec.handler())
			defer server.Close()

			f := newFixture(t, Config{})
			f.register(t, endpointFor(server))
			deliveries, err := f.dispatcher.Dispatch(ctx, testEvent("evt_1", outbox.EventTransactionPosted))
			if err != nil {
				t.Fatal(err)
			}
			d := deliveries[0]
			if d.Status != StatusFailed || d.LastStatusCode != http.StatusTooManyRequests {
				t.Fatalf("after 429: %+v", d)
			}
			if want := deliveryBase.Add(tc.wantDelay); !d.NextAttemptAt.Equal(want) {
				t.Fatalf("next attempt = %s, want %s", d.NextAttemptAt, want)
			}
		})
	}
}

func TestParseRetryAfterHTTPDate(t *testing.T) {
	when := deliveryBase.Add(90 * time.Second)
	if got := parseRetryAfter(when.Format(http.TimeFormat), deliveryBase); got != 90*time.Second {
		t.Fatalf("HTTP-date Retry-After = %s, want 90s", got)
	}
	if got := parseRetryAfter(deliveryBase.Add(-time.Minute).Format(http.TimeFormat), deliveryBase); got != 0 {
		t.Fatalf("past HTTP-date = %s, want 0 (no hint)", got)
	}
	if got := parseRetryAfter("-5", deliveryBase); got != 0 {
		t.Fatalf("negative seconds = %s, want 0", got)
	}
}

func TestMaxAttemptsExhaustionGoesDead(t *testing.T) {
	ctx := context.Background()
	rec := &receiver{respond: func(attempt int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadGateway)
	}}
	server := httptest.NewServer(rec.handler())
	defer server.Close()

	f := newFixture(t, Config{MaxAttempts: 3})
	f.register(t, endpointFor(server))
	if _, err := f.dispatcher.Dispatch(ctx, testEvent("evt_1", outbox.EventTransactionPosted)); err != nil {
		t.Fatal(err)
	}
	// Attempts 2 and 3 happen at their backoff times (10s, then 20s).
	for _, wait := range []time.Duration{10 * time.Second, 20 * time.Second} {
		f.clock.advance(wait)
		if _, err := f.dispatcher.ProcessDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	log, _ := f.store.ListDeliveries(ctx, DeliveryFilter{EventID: "evt_1"})
	d := log[0]
	if d.Status != StatusDead || d.Attempt != 3 || rec.hits() != 3 {
		t.Fatalf("after exhaustion: %+v, hits %d", d, rec.hits())
	}
	if !strings.Contains(d.LastError, "attempts exhausted") {
		t.Fatalf("dead reason should say attempts exhausted: %q", d.LastError)
	}
	f.clock.advance(time.Hour)
	res, _ := f.dispatcher.ProcessDue(ctx)
	if res.Claimed != 0 || rec.hits() != 3 {
		t.Fatal("dead delivery attempted again")
	}
}

type failingClient struct{ err error }

func (c failingClient) Do(req *http.Request) (*http.Response, error) { return nil, c.err }

func TestNetworkErrorRetriesAndLogStaysClean(t *testing.T) {
	ctx := context.Background()
	// A transport error as net/http produces it: the full URL —
	// token query and all — embedded in the error text.
	transportErr := &url.Error{
		Op:  "Post",
		URL: "https://hooks.example.com/hook?token=query-secret-value",
		Err: errors.New("dial tcp: connection refused"),
	}
	f := newFixture(t, Config{Client: failingClient{err: transportErr}})
	f.register(t, Endpoint{
		ID: "checkout", URL: "https://hooks.example.com/hook?token=query-secret-value",
		Secret: []byte("whsec_never_in_the_log"), Enabled: true,
	})

	deliveries, err := f.dispatcher.Dispatch(ctx, testEvent("evt_1", outbox.EventTransactionPosted))
	if err != nil {
		t.Fatal(err)
	}
	d := deliveries[0]
	if d.Status != StatusFailed || d.LastStatusCode != 0 {
		t.Fatalf("network failure should be retryable with no status code: %+v", d)
	}
	if !strings.Contains(d.LastError, "connection refused") {
		t.Fatalf("last error should keep the actionable part: %q", d.LastError)
	}
	// Neither the signing secret nor the URL token may reach the
	// delivery log in any rendering.
	for _, rendered := range []string{d.LastError, fmt.Sprintf("%+v", d), fmt.Sprintf("%#v", d)} {
		if strings.Contains(rendered, "never_in_the_log") || strings.Contains(rendered, "query-secret-value") {
			t.Fatalf("delivery log leaks credentials: %s", rendered)
		}
	}
}

func TestDisabledAfterEnqueueDefersThenResumes(t *testing.T) {
	ctx := context.Background()
	rec := &receiver{}
	server := httptest.NewServer(rec.handler())
	defer server.Close()

	f := newFixture(t, Config{})
	ep := f.register(t, endpointFor(server))
	ev := testEvent("evt_1", outbox.EventTransactionPosted)
	if _, err := f.dispatcher.Enqueue(ctx, ev); err != nil {
		t.Fatal(err)
	}
	// Operator pauses the endpoint before the worker ticks.
	if _, err := f.store.SetEndpointEnabled(ctx, ep.ID, false); err != nil {
		t.Fatal(err)
	}
	res, err := f.dispatcher.ProcessDue(ctx)
	if err != nil || res.Deferred != 1 || rec.hits() != 0 {
		t.Fatalf("disabled ProcessDue = %+v, %v, hits %d", res, err, rec.hits())
	}
	log, _ := f.store.ListDeliveries(ctx, DeliveryFilter{EventID: "evt_1"})
	if log[0].Status != StatusPending || log[0].Attempt != 0 {
		t.Fatalf("deferred delivery must stay pending with 0 attempts: %+v", log[0])
	}

	// Re-enable and let the deferral lapse: delivery resumes with
	// no per-delivery operator action.
	if _, err := f.store.SetEndpointEnabled(ctx, ep.ID, true); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(10 * time.Second)
	res, err = f.dispatcher.ProcessDue(ctx)
	if err != nil || res.Delivered != 1 || rec.hits() != 1 {
		t.Fatalf("resumed ProcessDue = %+v, %v, hits %d", res, err, rec.hits())
	}
}

// Several dispatchers racing over one store deliver each event
// exactly once to a healthy receiver (claims partition the pool).
func TestConcurrentDispatchersDeliverOnceEach(t *testing.T) {
	ctx := context.Background()
	rec := &receiver{}
	server := httptest.NewServer(rec.handler())
	defer server.Close()

	f := newFixture(t, Config{BatchSize: 8})
	f.register(t, endpointFor(server))
	const total = 32
	for i := 0; i < total; i++ {
		ev := testEvent(fmt.Sprintf("evt_%d", i), outbox.EventTransactionPosted)
		if _, err := f.dispatcher.Enqueue(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				res, err := f.dispatcher.ProcessDue(ctx)
				if err != nil || res.Claimed == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()
	if rec.hits() != total {
		t.Fatalf("receiver hits = %d, want exactly %d", rec.hits(), total)
	}
	delivered, _ := f.store.ListDeliveries(ctx, DeliveryFilter{Status: StatusDelivered})
	if len(delivered) != total {
		t.Fatalf("delivered in log = %d, want %d", len(delivered), total)
	}
}

func TestNewDispatcherRequiresStore(t *testing.T) {
	if _, err := NewDispatcher(nil, Config{}); err == nil {
		t.Fatal("nil store should be refused")
	}
}

// Shutdown cancelling the context mid-batch must neither lose the
// in-flight attempt's outcome nor wedge the unattempted deliveries
// as claimed: the next worker round picks them up.
func TestProcessDueContextCancelMidBatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rec := &receiver{respond: func(attempt int, w http.ResponseWriter) {
		cancel() // shutdown begins while the first attempt is in flight
		w.WriteHeader(http.StatusInternalServerError)
	}}
	server := httptest.NewServer(rec.handler())
	defer server.Close()

	f := newFixture(t, Config{})
	f.register(t, endpointFor(server))
	for _, id := range []string{"evt_1", "evt_2"} {
		if _, err := f.dispatcher.Enqueue(context.Background(),
			testEvent(id, outbox.EventTransactionPosted)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.dispatcher.ProcessDue(ctx); err == nil {
		t.Fatal("cancelled ProcessDue should report the context error")
	}
	log, _ := f.store.ListDeliveries(context.Background(), DeliveryFilter{})
	if len(log) != 2 {
		t.Fatalf("log = %d records, want 2", len(log))
	}
	// One delivery recorded its failed attempt; the other is still
	// pending with zero attempts — and claimable, not wedged.
	var failed, pending int
	for _, d := range log {
		switch {
		case d.Status == StatusFailed && d.Attempt == 1:
			failed++
		case d.Status == StatusPending && d.Attempt == 0:
			pending++
		}
	}
	if failed != 1 || pending != 1 {
		t.Fatalf("after cancel: %+v, want 1 failed + 1 pending", log)
	}
	claimed, err := f.store.ClaimDue(context.Background(), deliveryBase, 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("pending delivery not claimable after cancel: %v, %v", claimed, err)
	}
}
