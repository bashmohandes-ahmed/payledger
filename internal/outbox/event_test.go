package outbox

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

func TestNewTransactionPostedEvent(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	entries := []ledger.Entry{{Account: "alice", Amount: -2500}, {Account: "bob", Amount: 2500}}
	ev, err := NewTransactionPosted("tx_abc", "EUR", entries, at)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ev.ID, "evt_") || len(ev.ID) != 36 {
		t.Fatalf("event id %q, want evt_ + 32 hex chars", ev.ID)
	}
	if ev.Type != EventTransactionPosted || ev.AggregateType != AggregateTransaction || ev.AggregateID != "tx_abc" {
		t.Fatalf("event routing = %s %s/%s", ev.Type, ev.AggregateType, ev.AggregateID)
	}
	if ev.DedupeKey != "transaction_posted:tx_abc" {
		t.Fatalf("dedupe key %q", ev.DedupeKey)
	}
	var payload TransactionPostedPayload
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Version != 1 || payload.Currency != "EUR" || len(payload.Entries) != 2 ||
		payload.Entries[0].Amount != -2500 || !payload.PostedAt.Equal(at) {
		t.Fatalf("payload = %+v", payload)
	}
	// Mutating the caller's slice must not rewrite the event.
	entries[0].Amount = -1
	var again TransactionPostedPayload
	_ = json.Unmarshal(ev.Payload, &again)
	if again.Entries[0].Amount != -2500 {
		t.Fatal("payload shares the caller's entries slice")
	}
}

func TestNewAccountOpenedEventAndEnvelope(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	ev, err := NewAccountOpened("alice", "EUR", at)
	if err != nil {
		t.Fatal(err)
	}
	if ev.DedupeKey != "account_opened:alice" || ev.AggregateID != "alice" {
		t.Fatalf("event = %+v", ev)
	}
	ev.Attempts = 2
	body, err := MarshalEnvelope(ev)
	if err != nil {
		t.Fatal(err)
	}
	var env Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	if env.ID != ev.ID || env.Type != EventAccountOpened || env.Attempt != 3 {
		t.Fatalf("envelope = %+v, want attempt 3 (2 failed + this one)", env)
	}
	var payload AccountOpenedPayload
	if err := json.Unmarshal(env.Payload, &payload); err != nil || payload.AccountID != "alice" {
		t.Fatalf("payload = %+v err=%v", payload, err)
	}
	// The dedupe key is an internal constraint, not consumer data.
	if strings.Contains(string(body), "dedupe") {
		t.Fatal("envelope leaks dedupe key")
	}
}

func TestEventValidateRejectsBadEvents(t *testing.T) {
	good, _ := NewAccountOpened("alice", "EUR", time.Now())
	for name, mutate := range map[string]func(*Event){
		"no id":        func(e *Event) { e.ID = "" },
		"no type":      func(e *Event) { e.Type = "" },
		"no aggregate": func(e *Event) { e.AggregateID = "" },
		"no dedupe":    func(e *Event) { e.DedupeKey = "" },
		"bad payload":  func(e *Event) { e.Payload = json.RawMessage("{nope") },
		"zero time":    func(e *Event) { e.CreatedAt = time.Time{} },
		"neg attempts": func(e *Event) { e.Attempts = -1 },
	} {
		ev := good
		mutate(&ev)
		if err := ev.Validate(); err == nil {
			t.Errorf("%s: Validate should fail", name)
		}
	}
}

func TestEventIDsAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id, err := NewEventID()
		if err != nil {
			t.Fatal(err)
		}
		if seen[id] {
			t.Fatalf("duplicate event id %s", id)
		}
		seen[id] = true
	}
}
