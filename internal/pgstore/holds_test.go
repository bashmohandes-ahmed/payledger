package pgstore

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

// The hold queries' shape is the concurrency/idempotency guarantee;
// pin the load-bearing clauses the same way outbox_test pins claim
// SQL. Behaviour against a real Postgres is the gated integration
// test's job.
func TestHoldQuerySemantics(t *testing.T) {
	for _, want := range []string{
		"ON CONFLICT (idempotency_key) DO NOTHING", // reserve retry inserts nothing
		"RETURNING", // duplicate detection
		"'active'",  // holds start active
	} {
		if !strings.Contains(queryInsertHold, want) {
			t.Errorf("insert hold query missing %q:\n%s", want, queryInsertHold)
		}
	}
	if !strings.Contains(queryHoldByIDForUpdate, "FOR UPDATE") {
		t.Error("capture/release must lock the hold row")
	}
	// Held sum: only active, unexpired holds reserve funds — this
	// predicate is what makes lazy expiry correct.
	for _, want := range []string{"state = 'active'", "expires_at IS NULL OR expires_at > $2"} {
		if !strings.Contains(queryHeldSum, want) {
			t.Errorf("held sum missing %q:\n%s", want, queryHeldSum)
		}
		if !strings.Contains(queryBalances, strings.Replace(want, "$2", "$2", 1)) &&
			want == "state = 'active'" {
			t.Errorf("balances query missing %q:\n%s", want, queryBalances)
		}
	}
	// Settles are state-guarded: a settled hold cannot settle again.
	for name, q := range map[string]string{
		"capture": queryCaptureHold,
		"settle":  querySettleHold,
		"expire":  queryExpireHolds,
	} {
		if !strings.Contains(q, "state = 'active'") {
			t.Errorf("%s query is not state-guarded:\n%s", name, q)
		}
		if !strings.Contains(q, "RETURNING") {
			t.Errorf("%s query must RETURNING the settled hold:\n%s", name, q)
		}
	}
	if !strings.Contains(queryCaptureHold, "capture_transaction_id = $4") {
		t.Error("capture must link its transaction")
	}
	if !strings.Contains(queryExpireHolds, "expires_at <= $1") {
		t.Error("expiry sweep must only settle due holds")
	}
}

func TestValidateReserveAndCaptureHold(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	good := ledger.ReserveHoldRequest{
		IdempotencyKey: "auth-1", AccountID: "alice", DestinationID: "bob", Amount: 100,
	}
	if err := ValidateReserveHold(good, now); err != nil {
		t.Fatalf("valid reserve rejected: %v", err)
	}
	past := now.Add(-time.Minute)
	cases := []struct {
		name string
		req  ledger.ReserveHoldRequest
		want error
	}{
		{"no key", ledger.ReserveHoldRequest{AccountID: "alice", DestinationID: "bob", Amount: 1}, ErrEmptyIdempotencyKey},
		{"no source", ledger.ReserveHoldRequest{IdempotencyKey: "k", DestinationID: "bob", Amount: 1}, ledger.ErrEmptyAccountID},
		{"same account", ledger.ReserveHoldRequest{IdempotencyKey: "k", AccountID: "alice", DestinationID: "alice", Amount: 1}, ledger.ErrHoldSameAccount},
		{"zero amount", ledger.ReserveHoldRequest{IdempotencyKey: "k", AccountID: "alice", DestinationID: "bob"}, ledger.ErrInvalidHoldAmount},
		{"past expiry", ledger.ReserveHoldRequest{IdempotencyKey: "k", AccountID: "alice", DestinationID: "bob", Amount: 1, ExpiresAt: &past}, ledger.ErrHoldExpiryInPast},
	}
	for _, tc := range cases {
		if err := ValidateReserveHold(tc.req, now); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
	if err := ValidateCaptureHold("hold_1", "cap-1", 0); err != nil {
		t.Errorf("full capture (amount 0) rejected: %v", err)
	}
	if err := ValidateCaptureHold("", "cap-1", 0); !errors.Is(err, ledger.ErrUnknownHold) {
		t.Errorf("empty hold id err = %v", err)
	}
	if err := ValidateCaptureHold("hold_1", "", 0); !errors.Is(err, ErrEmptyIdempotencyKey) {
		t.Errorf("empty capture key err = %v", err)
	}
	if err := ValidateCaptureHold("hold_1", "cap-1", -1); !errors.Is(err, ledger.ErrInvalidHoldAmount) {
		t.Errorf("negative capture err = %v", err)
	}
	// The store and ledger share one empty-key error vocabulary.
	if ErrEmptyIdempotencyKey != ledger.ErrEmptyIdempotencyKey {
		t.Error("pgstore empty-key error must alias the ledger's")
	}
}
