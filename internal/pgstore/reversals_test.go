package pgstore

import (
	"errors"
	"strings"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

// The reversal queries' shape is the concurrency/idempotency
// guarantee; pin the load-bearing clauses the same way holds_test
// pins hold SQL. Behaviour against a real Postgres is the gated
// integration test's job.
func TestReversalQuerySemantics(t *testing.T) {
	for _, want := range []string{
		"ON CONFLICT (idempotency_key) DO NOTHING", // retry inserts nothing
		"RETURNING",      // duplicate detection
		"full_remaining", // the request shape is recorded
		"original_transaction_id",
	} {
		if !strings.Contains(queryInsertReversal, want) {
			t.Errorf("insert reversal query missing %q:\n%s", want, queryInsertReversal)
		}
	}
	// The original transaction row is locked before the refunded
	// total is read: that ordering is what serialises concurrent
	// refunds against the cumulative cap.
	if !strings.Contains(queryLockTransaction, "FOR UPDATE") {
		t.Error("reversal must lock the original transaction row")
	}
	if !strings.Contains(queryRefundedSum, "SUM(amount_minor)") ||
		!strings.Contains(queryRefundedSum, "original_transaction_id = $1") {
		t.Errorf("refunded sum must total one original's reversals:\n%s", queryRefundedSum)
	}
	if !strings.Contains(queryReversalByTransactionID, "transaction_id = $1") {
		t.Error("reverse-of-reversal check must look up by reversing transaction")
	}
	if !strings.Contains(queryReversalsForOriginal, "ORDER BY created_at, id") {
		t.Error("reversals for an original must read back in issue order")
	}
	if !strings.Contains(queryTransactionEntries, "ORDER BY position") {
		t.Error("entries must read back in posted order")
	}
}

func TestValidateReverseTransaction(t *testing.T) {
	good := ledger.ReverseTransactionRequest{
		IdempotencyKey: "refund-1", OriginalTransactionID: "tx_1", Amount: 100,
	}
	if err := ValidateReverseTransaction(good); err != nil {
		t.Fatalf("valid reversal rejected: %v", err)
	}
	// Amount 0 (full remaining) is a valid request shape.
	good.Amount = 0
	if err := ValidateReverseTransaction(good); err != nil {
		t.Fatalf("full-remaining reversal rejected: %v", err)
	}
	cases := []struct {
		name string
		req  ledger.ReverseTransactionRequest
		want error
	}{
		{"no key", ledger.ReverseTransactionRequest{OriginalTransactionID: "tx_1"}, ErrEmptyIdempotencyKey},
		{"no original", ledger.ReverseTransactionRequest{IdempotencyKey: "k"}, ledger.ErrUnknownTransaction},
		{"negative", ledger.ReverseTransactionRequest{
			IdempotencyKey: "k", OriginalTransactionID: "tx_1", Amount: -1,
		}, ledger.ErrInvalidReversalAmount},
		{"reason too long", ledger.ReverseTransactionRequest{
			IdempotencyKey: "k", OriginalTransactionID: "tx_1",
			Reason: strings.Repeat("x", ledger.MaxReversalReasonLen+1),
		}, ledger.ErrInvalidReversalReason},
	}
	for _, tc := range cases {
		if err := ValidateReverseTransaction(tc.req); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}
