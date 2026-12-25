package outbox

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

func TestHoldLifecycleEvents(t *testing.T) {
	at := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	expires := at.Add(24 * time.Hour)
	hold := ledger.Hold{
		ID: "hold_abc", AccountID: "alice", DestinationID: "bob",
		Amount: 4000, Currency: "EUR", State: ledger.HoldActive,
		IdempotencyKey: "auth-secret-key", ExpiresAt: &expires,
		CreatedAt: at,
	}
	builders := []struct {
		name string
		fn   func(ledger.Hold, time.Time) (Event, error)
		typ  EventType
	}{
		{"reserved", NewHoldReserved, EventHoldReserved},
		{"released", NewHoldReleased, EventHoldReleased},
		{"expired", NewHoldExpired, EventHoldExpired},
	}
	for _, b := range builders {
		ev, err := b.fn(hold, at)
		if err != nil {
			t.Fatalf("%s: %v", b.name, err)
		}
		if ev.Type != b.typ || ev.AggregateType != AggregateHold || ev.AggregateID != "hold_abc" {
			t.Fatalf("%s routing = %s %s/%s", b.name, ev.Type, ev.AggregateType, ev.AggregateID)
		}
		if ev.DedupeKey != string(b.typ)+":hold_abc" {
			t.Fatalf("%s dedupe = %q", b.name, ev.DedupeKey)
		}
		if strings.Contains(string(ev.Payload), "auth-secret-key") {
			t.Fatalf("%s payload leaks the reserve idempotency key", b.name)
		}
		var payload HoldPayload
		if err := json.Unmarshal(ev.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Version != 1 || payload.Amount != 4000 || payload.AccountID != "alice" ||
			payload.DestinationID != "bob" || payload.ExpiresAt == nil {
			t.Fatalf("%s payload = %+v", b.name, payload)
		}
	}

	hold.State = ledger.HoldCaptured
	hold.CapturedAmount = 1500
	hold.CaptureTxID = "tx_xyz"
	hold.CaptureKey = "cap-secret-key"
	ev, err := NewHoldCaptured(hold, at)
	if err != nil {
		t.Fatal(err)
	}
	var payload HoldPayload
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.State != "captured" || payload.CapturedAmount != 1500 || payload.CaptureTxID != "tx_xyz" {
		t.Fatalf("captured payload = %+v", payload)
	}
	if strings.Contains(string(ev.Payload), "cap-secret-key") {
		t.Fatal("captured payload leaks the capture idempotency key")
	}
}
