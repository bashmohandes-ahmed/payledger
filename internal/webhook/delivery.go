package webhook

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/outbox"
)

// Status is where a delivery stands. The four values are the whole
// lifecycle, and the delivery log is just these records read back:
//
//	pending   -- enqueued, never attempted, due at NextAttemptAt
//	failed    -- attempted, retryable failure, due again at NextAttemptAt
//	delivered -- receiver answered 2xx (terminal)
//	dead      -- permanent failure or attempts exhausted (terminal)
//
// "failed" and "pending" differ only in whether an attempt has
// happened; both are claimable when due. Dead is deliberately not
// called "failed": a dead delivery needs a human (fix the endpoint,
// then requeue), a failed one needs only time.
type Status string

const (
	StatusPending   Status = "pending"
	StatusDelivered Status = "delivered"
	StatusFailed    Status = "failed"
	StatusDead      Status = "dead"
)

// ErrDeliverySettled: an outcome was recorded for a delivery that is
// already delivered or dead. Terminal means terminal — a late or
// duplicated worker must not resurrect it.
var ErrDeliverySettled = errors.New("webhook: delivery already settled")

// ErrDeliveryNotFound is returned when recording an outcome (or
// releasing a claim) for an unknown delivery ID.
var ErrDeliveryNotFound = errors.New("webhook: delivery not found")

// ErrDuplicateDelivery: a delivery already exists for this
// (endpoint, event) pair. Fan-out is meant to be safely repeatable
// (a relay retrying Dispatch must not double-deliver), so the store
// enforces one delivery per pair and the dispatcher treats this as
// "already enqueued", not as a failure.
var ErrDuplicateDelivery = errors.New("webhook: delivery already exists for endpoint and event")

// Delivery is one (endpoint, event) delivery obligation and its log
// record. It deliberately contains no secret and no response body:
// the log answers "did it arrive, when, after how many attempts,
// and what did the receiver say last" without becoming a second
// copy of merchant data.
//
// Event is the snapshot being delivered. The in-memory store keeps
// it so retries POST byte-identical envelopes (only the attempt
// number and signature timestamp change); a Postgres-backed store
// would join back to outbox_events instead of duplicating the
// payload (migration 0006 has the foreign key for exactly that).
type Delivery struct {
	ID             string
	EndpointID     string
	EventID        string
	EventType      outbox.EventType
	Attempt        int // completed attempts
	Status         Status
	NextAttemptAt  time.Time
	LastStatusCode int // 0 when no HTTP response was received
	LastError      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	DeliveredAt    *time.Time
	Event          outbox.Event
}

// Terminal reports whether no further attempts will be made.
func (d Delivery) Terminal() bool {
	return d.Status == StatusDelivered || d.Status == StatusDead
}

// Due reports whether the delivery may be attempted at now.
func (d Delivery) Due(now time.Time) bool {
	return (d.Status == StatusPending || d.Status == StatusFailed) &&
		!d.NextAttemptAt.After(now)
}

// Validate checks the invariants the store and the SQL schema both
// enforce, so a bad record fails in Go with a readable error.
func (d Delivery) Validate() error {
	switch {
	case d.ID == "":
		return errors.New("webhook: delivery id is empty")
	case d.EndpointID == "":
		return errors.New("webhook: delivery endpoint id is empty")
	case d.EventID == "":
		return errors.New("webhook: delivery event id is empty")
	case d.EventType == "":
		return errors.New("webhook: delivery event type is empty")
	case d.Attempt < 0:
		return errors.New("webhook: delivery attempt is negative")
	case d.CreatedAt.IsZero():
		return errors.New("webhook: delivery created_at is zero")
	}
	switch d.Status {
	case StatusPending, StatusFailed:
		if d.NextAttemptAt.IsZero() {
			return errors.New("webhook: undelivered delivery has no next attempt time")
		}
		if d.DeliveredAt != nil {
			return errors.New("webhook: undelivered delivery has delivered_at set")
		}
	case StatusDelivered:
		if d.DeliveredAt == nil {
			return errors.New("webhook: delivered delivery has no delivered_at")
		}
	case StatusDead:
		if d.DeliveredAt != nil {
			return errors.New("webhook: dead delivery has delivered_at set")
		}
	default:
		return fmt.Errorf("webhook: unknown delivery status %q", d.Status)
	}
	if d.LastStatusCode != 0 && (d.LastStatusCode < 100 || d.LastStatusCode > 599) {
		return fmt.Errorf("webhook: last status code %d is not an HTTP status", d.LastStatusCode)
	}
	// The snapshot must be the event the record claims to deliver;
	// a mismatch would POST one event and log another.
	if err := d.Event.Validate(); err != nil {
		return fmt.Errorf("webhook: delivery event snapshot: %w", err)
	}
	if d.Event.ID != d.EventID || d.Event.Type != d.EventType {
		return errors.New("webhook: delivery event snapshot does not match event id/type")
	}
	return nil
}

// OutcomeKind classifies one attempt (or non-attempt) for the store.
type OutcomeKind int

const (
	// OutcomeDelivered: receiver answered 2xx.
	OutcomeDelivered OutcomeKind = iota
	// OutcomeRetry: retryable failure; next attempt at NextAttemptAt.
	OutcomeRetry
	// OutcomeDead: permanent failure, or attempts exhausted.
	OutcomeDead
	// OutcomeDeferred: no attempt was made (endpoint disabled since
	// enqueue). Attempt count and last status are untouched; the
	// delivery simply becomes due again at NextAttemptAt, so
	// re-enabling the endpoint resumes delivery on its own.
	OutcomeDeferred
)

// AttemptOutcome is what the dispatcher reports back to the store
// after claiming a delivery. Error is operator-facing text the
// dispatcher has already sanitised — it must never contain the
// endpoint secret or the response body.
type AttemptOutcome struct {
	Kind          OutcomeKind
	At            time.Time
	StatusCode    int
	Error         string
	NextAttemptAt time.Time // for OutcomeRetry and OutcomeDeferred
}

func (o AttemptOutcome) validate() error {
	if o.At.IsZero() {
		return errors.New("webhook: outcome time is zero")
	}
	switch o.Kind {
	case OutcomeDelivered, OutcomeDead:
	case OutcomeRetry, OutcomeDeferred:
		if o.NextAttemptAt.IsZero() {
			return errors.New("webhook: retry/deferred outcome has no next attempt time")
		}
	default:
		return fmt.Errorf("webhook: unknown outcome kind %d", int(o.Kind))
	}
	if o.StatusCode != 0 && (o.StatusCode < 100 || o.StatusCode > 599) {
		return fmt.Errorf("webhook: outcome status code %d is not an HTTP status", o.StatusCode)
	}
	return nil
}

// applyOutcome moves the delivery to its next state. It is the one
// place status transitions happen, so the store implementations
// cannot drift apart on what "retry" or "dead" means.
func (d *Delivery) applyOutcome(o AttemptOutcome) error {
	if err := o.validate(); err != nil {
		return err
	}
	if d.Terminal() {
		return fmt.Errorf("%w: %s is %s", ErrDeliverySettled, d.ID, d.Status)
	}
	d.UpdatedAt = o.At
	switch o.Kind {
	case OutcomeDeferred:
		d.LastError = o.Error
		d.NextAttemptAt = o.NextAttemptAt
		// Status stays pending/failed: nothing was attempted.
	case OutcomeDelivered:
		d.Attempt++
		d.Status = StatusDelivered
		d.LastStatusCode = o.StatusCode
		d.LastError = ""
		at := o.At
		d.DeliveredAt = &at
	case OutcomeRetry:
		d.Attempt++
		d.Status = StatusFailed
		d.LastStatusCode = o.StatusCode
		d.LastError = o.Error
		d.NextAttemptAt = o.NextAttemptAt
	case OutcomeDead:
		d.Attempt++
		d.Status = StatusDead
		d.LastStatusCode = o.StatusCode
		d.LastError = o.Error
	}
	return nil
}

// NewDeliveryID returns "whd_" + 128 bits of hex, unique without
// coordination between dispatcher processes (same reasoning as
// outbox event IDs).
func NewDeliveryID() (string, error) { return newID("whd_") }

// NewEndpointID returns "whe_" + 128 bits of hex.
func NewEndpointID() (string, error) { return newID("whe_") }

func newID(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("webhook: generate id: %w", err)
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

func (d Delivery) clone() Delivery {
	if d.DeliveredAt != nil {
		at := *d.DeliveredAt
		d.DeliveredAt = &at
	}
	d.Event.Payload = append([]byte(nil), d.Event.Payload...)
	return d
}
