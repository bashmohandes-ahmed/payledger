package outbox

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

func TestTransactionReversedEvent(t *testing.T) {
	at := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	view := ledger.ReversalView{
		Reversal: ledger.Reversal{
			ID: "rev_abc", OriginalTransactionID: "tx_original",
			TransactionID: "tx_reversing", Amount: 1500, Currency: "EUR",
			Reason: "item returned", IdempotencyKey: "refund-secret-key",
			Entries:   []ledger.Entry{{Account: "bob", Amount: -1500}, {Account: "alice", Amount: 1500}},
			CreatedAt: at,
		},
		OriginalAmount: 4000, RefundedAmount: 2500, RemainingRefundable: 1500,
	}
	ev, err := NewTransactionReversed(view, at)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Type != EventTransactionReversed || ev.AggregateType != AggregateReversal || ev.AggregateID != "rev_abc" {
		t.Fatalf("routing = %s %s/%s", ev.Type, ev.AggregateType, ev.AggregateID)
	}
	if ev.DedupeKey != "transaction_reversed:rev_abc" {
		t.Fatalf("dedupe = %q", ev.DedupeKey)
	}
	if strings.Contains(string(ev.Payload), "refund-secret-key") {
		t.Fatal("payload leaks the reversal idempotency key")
	}
	var payload TransactionReversedPayload
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Version != 1 || payload.ReversalID != "rev_abc" ||
		payload.OriginalTransactionID != "tx_original" ||
		payload.TransactionID != "tx_reversing" || payload.Amount != 1500 ||
		payload.Reason != "item returned" || payload.OriginalAmount != 4000 ||
		payload.RefundedAmount != 2500 || payload.RemainingRefundable != 1500 ||
		len(payload.Entries) != 2 || payload.Entries[0].Amount != -1500 {
		t.Fatalf("payload = %+v", payload)
	}
	// The envelope carries the type for routing without parsing the
	// payload first.
	envelope, err := MarshalEnvelope(ev)
	if err != nil || !strings.Contains(string(envelope), `"type":"transaction_reversed"`) {
		t.Fatalf("envelope = %s, %v", envelope, err)
	}
}
