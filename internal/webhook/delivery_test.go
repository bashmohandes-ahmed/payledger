package webhook

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/outbox"
)

var deliveryBase = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

// testEvent builds a valid outbox event of the given type without
// going through a ledger posting — delivery cares about the
// envelope, not the payload's contents.
func testEvent(id string, typ outbox.EventType) outbox.Event {
	return outbox.Event{
		ID: id, Type: typ,
		AggregateType: outbox.AggregateTransaction, AggregateID: "tx_1",
		DedupeKey: string(typ) + ":tx_1",
		Payload:   json.RawMessage(`{"version":1}`),
		CreatedAt: deliveryBase, AvailableAt: deliveryBase,
	}
}

func pendingDelivery() Delivery {
	ev := testEvent("evt_1", outbox.EventTransactionPosted)
	return Delivery{
		ID: "whd_1", EndpointID: "checkout", EventID: ev.ID, EventType: ev.Type,
		Status: StatusPending, NextAttemptAt: deliveryBase,
		CreatedAt: deliveryBase, UpdatedAt: deliveryBase, Event: ev,
	}
}

func TestDeliveryTransitions(t *testing.T) {
	d := pendingDelivery()
	if !d.Due(deliveryBase) || d.Terminal() {
		t.Fatal("fresh pending delivery should be due and not terminal")
	}

	// Retryable failure: pending -> failed, attempt counted, due
	// only at the scheduled time.
	next := deliveryBase.Add(time.Minute)
	if err := d.applyOutcome(AttemptOutcome{
		Kind: OutcomeRetry, At: deliveryBase, StatusCode: 500,
		Error: "endpoint returned 500", NextAttemptAt: next,
	}); err != nil {
		t.Fatal(err)
	}
	if d.Status != StatusFailed || d.Attempt != 1 || d.LastStatusCode != 500 {
		t.Fatalf("after retry outcome: %+v", d)
	}
	if d.Due(deliveryBase) || !d.Due(next) {
		t.Fatal("failed delivery should be due at NextAttemptAt, not before")
	}

	// Deferral (endpoint disabled) is not an attempt.
	if err := d.applyOutcome(AttemptOutcome{
		Kind: OutcomeDeferred, At: next, Error: "endpoint disabled",
		NextAttemptAt: next.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if d.Attempt != 1 || d.Status != StatusFailed || d.LastStatusCode != 500 {
		t.Fatalf("deferral must not count as an attempt: %+v", d)
	}

	// Success settles it and clears the last error.
	at := next.Add(2 * time.Minute)
	if err := d.applyOutcome(AttemptOutcome{
		Kind: OutcomeDelivered, At: at, StatusCode: 204,
	}); err != nil {
		t.Fatal(err)
	}
	if d.Status != StatusDelivered || !d.Terminal() || d.Attempt != 2 ||
		d.DeliveredAt == nil || !d.DeliveredAt.Equal(at) || d.LastError != "" {
		t.Fatalf("after delivery: %+v", d)
	}

	// Terminal means terminal.
	err := d.applyOutcome(AttemptOutcome{Kind: OutcomeRetry, At: at, NextAttemptAt: at})
	if !errors.Is(err, ErrDeliverySettled) {
		t.Fatalf("outcome on delivered delivery: err = %v, want ErrDeliverySettled", err)
	}
}

func TestDeliveryDeadTransition(t *testing.T) {
	d := pendingDelivery()
	if err := d.applyOutcome(AttemptOutcome{
		Kind: OutcomeDead, At: deliveryBase, StatusCode: 400,
		Error: "endpoint returned 400 (permanent failure, not retried)",
	}); err != nil {
		t.Fatal(err)
	}
	if d.Status != StatusDead || !d.Terminal() || d.Due(deliveryBase.Add(time.Hour)) {
		t.Fatalf("dead delivery must never be due again: %+v", d)
	}
}

func TestDeliveryValidateCatchesInconsistentRecords(t *testing.T) {
	if err := pendingDelivery().Validate(); err != nil {
		t.Fatalf("pending delivery should validate: %v", err)
	}
	cases := map[string]func(*Delivery){
		"unknown status":     func(d *Delivery) { d.Status = "in_flight" },
		"no next attempt":    func(d *Delivery) { d.NextAttemptAt = time.Time{} },
		"negative attempt":   func(d *Delivery) { d.Attempt = -1 },
		"bad status code":    func(d *Delivery) { d.LastStatusCode = 42 },
		"snapshot mismatch":  func(d *Delivery) { d.EventID = "evt_other" },
		"delivered no stamp": func(d *Delivery) { d.Status = StatusDelivered },
		"empty endpoint":     func(d *Delivery) { d.EndpointID = "" },
	}
	for name, mutate := range cases {
		d := pendingDelivery()
		mutate(&d)
		if err := d.Validate(); err == nil {
			t.Errorf("%s: Validate should fail", name)
		}
	}
}

func TestDeliveryIDsArePrefixedAndUnique(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 100; i++ {
		id, err := NewDeliveryID()
		if err != nil {
			t.Fatal(err)
		}
		if len(id) != len("whd_")+32 || id[:4] != "whd_" {
			t.Fatalf("unexpected delivery id shape %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate delivery id %q", id)
		}
		seen[id] = true
	}
}
