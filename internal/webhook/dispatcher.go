package webhook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/outbox"
)

// Delivery headers beyond the signature. Receivers route and
// deduplicate on these without parsing the body first; the event ID
// is the dedupe key (delivery is at-least-once, so the same event
// can legitimately arrive twice).
const (
	EventIDHeader     = "PayLedger-Event-Id"
	EventTypeHeader   = "PayLedger-Event-Type"
	DeliveryIDHeader  = "PayLedger-Delivery-Id"
	userAgent         = "PayLedger-Webhooks/1.0"
	maxResponseDrain  = 4096 // bytes of response body read and discarded
	defaultMaxRetryIn = time.Hour
)

// HTTPClient is the slice of *http.Client the dispatcher needs.
// Injected so tests can fail requests deterministically; production
// passes nil and gets a client that does not follow redirects (see
// NewDispatcher).
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// Config tunes a Dispatcher. Zero values get the defaults noted per
// field.
type Config struct {
	// MaxAttempts is the total attempts (first try plus retries)
	// before a delivery goes dead. Default 8, matching the outbox
	// relay: with the default backoff that is roughly four minutes
	// of retries — enough for a receiver deploy, short enough that
	// a broken endpoint surfaces the same hour.
	MaxAttempts int
	// Backoff schedules retries (default outbox.DefaultBackoff).
	Backoff outbox.Backoff
	// Timeout bounds one attempt, connect through response body.
	// Default 10s: a receiver that cannot answer in 10s is down for
	// practical purposes, and holding the worker longer only delays
	// every other endpoint's deliveries.
	Timeout time.Duration
	// BatchSize caps deliveries claimed per ProcessDue. Default 50.
	BatchSize int
	// MaxRetryAfter caps a receiver's Retry-After hint. Default 1h.
	// A receiver asking for a day is either broken or hostile; the
	// cap keeps the delivery log honest about when we will retry.
	MaxRetryAfter time.Duration
	// Client performs requests; nil uses a redirect-refusing
	// http.Client. Now is the clock; nil uses time.Now. Both are
	// injectable so retry timing is exact in tests.
	Client HTTPClient
	Now    func() time.Time
}

func (c Config) withDefaults() Config {
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 8
	}
	if c.Backoff.Base <= 0 && c.Backoff.Max <= 0 {
		c.Backoff = outbox.DefaultBackoff()
	}
	if c.Timeout <= 0 {
		c.Timeout = 10 * time.Second
	}
	if c.BatchSize <= 0 {
		c.BatchSize = 50
	}
	if c.MaxRetryAfter <= 0 {
		c.MaxRetryAfter = defaultMaxRetryIn
	}
	if c.Client == nil {
		c.Client = &http.Client{
			// Do not follow redirects. A 3xx from a webhook receiver
			// is a misconfiguration, and following it would POST a
			// signed payload to a host the operator never registered
			// (and may not control). The 3xx is recorded as a
			// permanent failure instead, where a human will see it.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// Dispatcher fans outbox events out to registered endpoints and
// performs deliveries with signing, classification and retry
// scheduling. It is safe for concurrent use; the store's claiming
// is what keeps two dispatchers from attempting one delivery.
type Dispatcher struct {
	store Store
	cfg   Config
}

func NewDispatcher(store Store, cfg Config) (*Dispatcher, error) {
	if store == nil {
		return nil, errors.New("webhook: dispatcher store is nil")
	}
	return &Dispatcher{store: store, cfg: cfg.withDefaults()}, nil
}

func (d *Dispatcher) now() time.Time { return d.cfg.Now().UTC() }

// Enqueue fans ev out to every enabled endpoint subscribed to its
// type, creating one pending delivery per endpoint, due immediately.
// It performs no HTTP: call ProcessDue to attempt deliveries (a
// worker loop calling ProcessDue on a ticker is the intended shape,
// so retries happen even when no new events arrive).
//
// Enqueue is safely repeatable for the same event: pairs that
// already have a delivery return the existing record instead of
// creating a duplicate, so a relay that retries after a crash does
// not double-deliver.
func (d *Dispatcher) Enqueue(ctx context.Context, ev outbox.Event) ([]Delivery, error) {
	if err := ev.Validate(); err != nil {
		return nil, err
	}
	endpoints, err := d.store.ListEndpoints(ctx)
	if err != nil {
		return nil, fmt.Errorf("webhook: list endpoints: %w", err)
	}
	now := d.now()
	var out []Delivery
	var errs []error
	for _, ep := range endpoints {
		if !ep.Wants(ev.Type) {
			continue
		}
		id, err := NewDeliveryID()
		if err != nil {
			return out, err
		}
		delivery := Delivery{
			ID: id, EndpointID: ep.ID, EventID: ev.ID, EventType: ev.Type,
			Status: StatusPending, NextAttemptAt: now,
			CreatedAt: now, UpdatedAt: now, Event: ev,
		}
		switch err := d.store.Enqueue(ctx, delivery); {
		case err == nil:
			out = append(out, delivery)
		case errors.Is(err, ErrDuplicateDelivery):
			existing, lerr := d.store.ListDeliveries(ctx, DeliveryFilter{EndpointID: ep.ID, EventID: ev.ID})
			if lerr == nil && len(existing) == 1 {
				out = append(out, existing[0])
			} else {
				errs = append(errs, fmt.Errorf("webhook: reload duplicate delivery for endpoint %s: %v", ep.ID, lerr))
			}
		default:
			// One endpoint's enqueue failure must not starve the
			// others; collect and continue, like the outbox relay.
			errs = append(errs, fmt.Errorf("webhook: enqueue for endpoint %s: %w", ep.ID, err))
		}
	}
	return out, errors.Join(errs...)
}

// Dispatch enqueues ev and immediately processes everything due
// (including retries of earlier events that happen to be due — a
// worker waking up should clear the whole due pool, not just its
// own event). It returns the deliveries for ev as they stand after
// that round. Long-running deployments should still call ProcessDue
// periodically; Dispatch alone would never retry a failure until
// the next event arrived.
func (d *Dispatcher) Dispatch(ctx context.Context, ev outbox.Event) ([]Delivery, error) {
	deliveries, err := d.Enqueue(ctx, ev)
	if err != nil {
		return deliveries, err
	}
	if _, err := d.ProcessDue(ctx); err != nil {
		return deliveries, err
	}
	// Re-read so callers see post-attempt state, not the pending
	// records Enqueue created.
	refreshed, err := d.store.ListDeliveries(ctx, DeliveryFilter{EventID: ev.ID})
	if err != nil {
		return deliveries, fmt.Errorf("webhook: reload deliveries: %w", err)
	}
	// ListDeliveries returns every delivery for the event; keep only
	// the ones this dispatch is responsible for (an endpoint
	// registered later must not appear in an earlier dispatch's
	// result — it never got this event).
	mine := make(map[string]bool, len(deliveries))
	for _, del := range deliveries {
		mine[del.ID] = true
	}
	out := refreshed[:0]
	for _, del := range refreshed {
		if mine[del.ID] {
			out = append(out, del)
		}
	}
	return out, nil
}

// ProcessResult summarises one ProcessDue round.
type ProcessResult struct {
	Claimed   int
	Delivered int
	Retried   int // retryable failure, next attempt scheduled
	Dead      int // permanent failure or attempts exhausted
	Deferred  int // endpoint disabled; no attempt made
}

// ProcessDue claims one batch of due deliveries and attempts each
// exactly once, sequentially. Sequential is deliberate for now: it
// bounds load on any single receiver, keeps the delivery log's
// ordering explainable, and a slow endpoint is bounded by Timeout.
// (Parallelism across endpoints is a scaling knob for later; the
// claim contract already allows several dispatchers to run.)
//
// A failed delivery never blocks the batch. Per-delivery store
// errors are joined into the returned error; the counts say what
// still landed.
func (d *Dispatcher) ProcessDue(ctx context.Context) (ProcessResult, error) {
	var res ProcessResult
	claimed, err := d.store.ClaimDue(ctx, d.now(), d.cfg.BatchSize)
	if err != nil {
		return res, fmt.Errorf("webhook: claim due deliveries: %w", err)
	}
	res.Claimed = len(claimed)
	var errs []error
	for i, delivery := range claimed {
		if err := ctx.Err(); err != nil {
			// Shutdown mid-batch: hand the unattempted claims back
			// so the next ProcessDue (this process or a successor)
			// picks them up immediately instead of waiting.
			// WithoutCancel: releasing with the cancelled context
			// would fail and wedge the deliveries as claimed.
			for _, rest := range claimed[i:] {
				_ = d.store.ReleaseClaim(context.WithoutCancel(ctx), rest.ID)
			}
			errs = append(errs, err)
			break
		}
		d.attempt(ctx, delivery, &res, &errs)
	}
	return res, errors.Join(errs...)
}

func (d *Dispatcher) attempt(ctx context.Context, delivery Delivery, res *ProcessResult, errs *[]error) {
	now := d.now()
	endpoint, err := d.store.Endpoint(ctx, delivery.EndpointID)
	switch {
	case errors.Is(err, ErrEndpointNotFound):
		// The registration is gone; this can never be delivered.
		d.record(ctx, delivery, AttemptOutcome{
			Kind: OutcomeDead, At: now,
			Error: "endpoint no longer registered",
		}, res, errs)
		return
	case err != nil:
		*errs = append(*errs, fmt.Errorf("webhook: load endpoint %s: %w", delivery.EndpointID, err))
		_ = d.store.ReleaseClaim(context.WithoutCancel(ctx), delivery.ID)
		return
	case !endpoint.Enabled:
		// Disabled after enqueue: pause, do not punish. Deferring
		// by one backoff step keeps the claim loop from spinning on
		// it, and re-enabling resumes delivery without operator
		// action on individual deliveries.
		d.record(ctx, delivery, AttemptOutcome{
			Kind: OutcomeDeferred, At: now,
			Error:         "endpoint disabled",
			NextAttemptAt: now.Add(d.cfg.Backoff.Delay(delivery.Attempt + 1)),
		}, res, errs)
		return
	}

	outcome := d.post(ctx, endpoint, delivery, now)
	d.record(ctx, delivery, outcome, res, errs)
}

func (d *Dispatcher) record(ctx context.Context, delivery Delivery, o AttemptOutcome, res *ProcessResult, errs *[]error) {
	// WithoutCancel: the attempt already happened, so its outcome
	// must land even if shutdown cancelled ctx mid-request —
	// otherwise the delivery stays claimed and unrecorded.
	if _, err := d.store.RecordOutcome(context.WithoutCancel(ctx), delivery.ID, o); err != nil {
		*errs = append(*errs, fmt.Errorf("webhook: record outcome for delivery %s: %w", delivery.ID, err))
		return
	}
	switch o.Kind {
	case OutcomeDelivered:
		res.Delivered++
	case OutcomeRetry:
		res.Retried++
	case OutcomeDead:
		res.Dead++
	case OutcomeDeferred:
		res.Deferred++
	}
}

// post performs one HTTP attempt and classifies the result:
//
//	2xx               delivered
//	429, 5xx, network retryable, backoff (Retry-After honoured on 429)
//	other 4xx, 3xx    permanent: the receiver understood and refused,
//	                  or is misconfigured; retrying the identical
//	                  signed bytes cannot change the answer, so the
//	                  delivery goes dead immediately where a human
//	                  will see it instead of burning attempts.
//
// Retryable failures also go dead once MaxAttempts is reached.
func (d *Dispatcher) post(ctx context.Context, endpoint Endpoint, delivery Delivery, now time.Time) AttemptOutcome {
	attemptNumber := delivery.Attempt + 1

	// The envelope's attempt field is the receiver's hint that this
	// is a redelivery; MarshalEnvelope derives it from Attempts+1,
	// so hand it the completed-attempt count.
	ev := delivery.Event
	ev.Attempts = delivery.Attempt
	body, err := outbox.MarshalEnvelope(ev)
	if err != nil {
		return AttemptOutcome{Kind: OutcomeDead, At: now,
			Error: "marshal event envelope: " + err.Error()}
	}
	// Sign the exact bytes being sent, at send time: a signature
	// minted at enqueue would be stale (outside the replay window)
	// by the time a retry goes out.
	signature, err := Sign(endpoint.Secret, now, body)
	if err != nil {
		// Empty secret is a registration bug validation should have
		// caught; retrying cannot fix it.
		return AttemptOutcome{Kind: OutcomeDead, At: now,
			Error: "sign payload: " + err.Error()}
	}

	reqCtx, cancel := context.WithTimeout(ctx, d.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint.URL, bytes.NewReader(body))
	if err != nil {
		return AttemptOutcome{Kind: OutcomeDead, At: now,
			Error: "build request: invalid endpoint url"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set(HeaderName, signature)
	req.Header.Set(EventIDHeader, delivery.EventID)
	req.Header.Set(EventTypeHeader, string(delivery.EventType))
	req.Header.Set(DeliveryIDHeader, delivery.ID)

	resp, err := d.cfg.Client.Do(req)
	finished := d.now()
	if err != nil {
		if ctx.Err() != nil {
			// Our own shutdown, not the receiver's failure. The
			// attempt still counts (the request may have arrived —
			// at-least-once covers it) but classify as retryable
			// with the shortest delay so a successor picks it up.
			return d.retryOutcome(attemptNumber, finished, 0,
				"delivery interrupted: "+sanitiseTransportError(err), 0)
		}
		return d.retryOutcome(attemptNumber, finished, 0,
			"request failed: "+sanitiseTransportError(err), 0)
	}
	defer resp.Body.Close()
	// Drain a bounded amount so the connection can be reused; the
	// body itself is never stored — it is receiver-controlled text
	// and the log needs the status, not their error page.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseDrain))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return AttemptOutcome{Kind: OutcomeDelivered, At: finished, StatusCode: resp.StatusCode}
	case resp.StatusCode == http.StatusTooManyRequests:
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), finished)
		return d.retryOutcome(attemptNumber, finished, resp.StatusCode,
			"endpoint returned 429 (rate limited)", retryAfter)
	case resp.StatusCode >= 500 && resp.StatusCode < 600:
		return d.retryOutcome(attemptNumber, finished, resp.StatusCode,
			fmt.Sprintf("endpoint returned %d", resp.StatusCode), 0)
	default:
		// Other 4xx and any 3xx the client surfaced: permanent.
		// 408 is the one arguable case; receivers that time out
		// usually close the connection (a network error, retried)
		// rather than answering 408, and treating a deliberate 408
		// as refusal keeps the rule explainable: 429 is the only
		// "ask again later" a receiver can send.
		return AttemptOutcome{Kind: OutcomeDead, At: finished, StatusCode: resp.StatusCode,
			Error: fmt.Sprintf("endpoint returned %d (permanent failure, not retried)", resp.StatusCode)}
	}
}

// retryOutcome schedules the next attempt, or goes dead when this
// attempt exhausted MaxAttempts. retryAfter (from a 429) is a floor
// on the delay, capped at MaxRetryAfter: the receiver asked us to
// wait at least that long, and the backoff may ask for longer.
func (d *Dispatcher) retryOutcome(attemptNumber int, at time.Time, statusCode int, message string, retryAfter time.Duration) AttemptOutcome {
	if attemptNumber >= d.cfg.MaxAttempts {
		return AttemptOutcome{Kind: OutcomeDead, At: at, StatusCode: statusCode,
			Error: fmt.Sprintf("%s (attempts exhausted after %d)", message, attemptNumber)}
	}
	backoff := d.cfg.Backoff.Delay(attemptNumber)
	delay := backoff
	if retryAfter > delay {
		// Only the receiver's hint is capped; our own backoff is
		// already bounded by Backoff.Max.
		delay = min(retryAfter, max(d.cfg.MaxRetryAfter, backoff))
	}
	return AttemptOutcome{Kind: OutcomeRetry, At: at, StatusCode: statusCode,
		Error: message, NextAttemptAt: at.Add(delay)}
}

// parseRetryAfter reads a Retry-After header in either form HTTP
// allows: delay-seconds or an HTTP-date. Unparseable, negative or
// past values mean "no hint" — the backoff schedule applies.
func parseRetryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(header); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(header); err == nil {
		if delay := when.Sub(now); delay > 0 {
			return delay
		}
	}
	return 0
}

// sanitiseTransportError strips the request URL out of transport
// errors. url.Error embeds the full URL, and endpoint URLs can
// carry tokens in the query string; the delivery log must not
// become a copy of them. The inner error (DNS, connection refused,
// timeout) is the part operators act on.
func sanitiseTransportError(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	return err.Error()
}
