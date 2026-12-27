package ledger

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

// Reversals survive restart exactly like postings and holds: the
// link, the cumulative refunded total and idempotent-retry
// recognition all come back, and the remainder can still be
// refunded afterwards.
func TestRecoverPreservesReversals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j := openJournal(t, path)
	l := NewWithJournal(j)
	for _, id := range []string{"external", "alice", "bob"} {
		if err := l.OpenAccount(id, "EUR"); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := l.Post("fund-1", "EUR", []Entry{{"external", -10000}, {"alice", 10000}}); err != nil {
		t.Fatal(err)
	}
	payTx, _, err := l.Post("pay-1", "EUR", []Entry{{"alice", -4000}, {"bob", 4000}})
	if err != nil {
		t.Fatal(err)
	}
	first, _, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "refund-1", OriginalTransactionID: payTx, Amount: 1500,
		Reason: "item returned",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	j2 := openJournal(t, path)
	defer j2.Close()
	l2, res, err := Recover(j2)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	// 3 accounts + funding + payment + reversal.
	if res.Applied != 6 || res.Truncated {
		t.Fatalf("replay = %+v, want 6 applied", res)
	}
	if b, _ := l2.Balance("alice"); b != 7500 {
		t.Fatalf("alice after recover = %d, want 7500", b)
	}
	if b, _ := l2.Balance("bob"); b != 2500 {
		t.Fatalf("bob after recover = %d, want 2500", b)
	}
	view, err := l2.GetTransaction(payTx)
	if err != nil || view.RefundedAmount != 1500 || view.RemainingRefundable != 2500 ||
		len(view.Reversals) != 1 || view.Reversals[0].Reason != "item returned" {
		t.Fatalf("original after recover = %+v, %v", view, err)
	}
	// Retry after restart is still a duplicate, not a second refund.
	if again, dup, err := l2.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "refund-1", OriginalTransactionID: payTx, Amount: 1500,
		Reason: "item returned",
	}); err != nil || !dup || again.Reversal.ID != first.Reversal.ID {
		t.Fatalf("retry after recover: %+v dup=%v err=%v", again, dup, err)
	}
	// The cap survived too: 2501 more would exceed the original.
	if _, _, err := l2.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "refund-2", OriginalTransactionID: payTx, Amount: 2501,
	}); !errors.Is(err, ErrRefundExceedsOriginal) {
		t.Fatalf("over-refund after recover err = %v", err)
	}
	// Refund the remainder; IDs continue instead of being reissued.
	rest, dup, err := l2.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "refund-3", OriginalTransactionID: payTx, Amount: 0,
	})
	if err != nil || dup || rest.Reversal.Amount != 2500 || rest.Reversal.ID != "rev_000002" {
		t.Fatalf("remainder after recover = %+v dup=%v err=%v", rest, dup, err)
	}
	// And a reversal recovered from the journal still cannot itself
	// be reversed.
	if _, _, err := l2.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "undo", OriginalTransactionID: first.Reversal.TransactionID, Amount: 1,
	}); !errors.Is(err, ErrCannotReverseReversal) {
		t.Fatalf("reverse recovered reversal err = %v", err)
	}
}

// A journal failure during a refund leaves balances, the refunded
// total and idempotency exactly as they were, so the client can
// retry with the same key.
func TestReversalJournalFailureLeavesStateUnchanged(t *testing.T) {
	boom := errors.New("disk on fire")
	l, txID := paid(t)
	l.wal = failingJournal{err: boom}
	if _, _, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "refund-1", OriginalTransactionID: txID, Amount: 1000,
	}); !errors.Is(err, boom) {
		t.Fatalf("refund err = %v, want wrapped boom", err)
	}
	if b, _ := l.Balance("bob"); b != 4000 {
		t.Fatalf("failed refund moved money: bob=%d", b)
	}
	if view, _ := l.GetTransaction(txID); view.RefundedAmount != 0 || len(view.Reversals) != 0 {
		t.Fatalf("failed refund recorded: %+v", view)
	}
	l.wal = nil
	view := refund(t, l, "refund-1", txID, 1000) // same key succeeds as new
	if view.Reversal.ID != "rev_000001" {
		t.Fatalf("reversal id after failed refund = %s, want rev_000001", view.Reversal.ID)
	}
}

// Recovery re-checks the reversal invariants: a journal whose
// reversal records over-refund, reverse a reversal, or carry
// entries that are not the reversing entries is corrupt in a way
// the CRC did not catch, and recovery must fail loudly.
func TestRecoverRejectsBadReversalRecords(t *testing.T) {
	base := []store.Record{
		{Type: store.RecordAccountOpened, AccountID: "alice", Currency: "EUR"},
		{Type: store.RecordAccountOpened, AccountID: "bob", Currency: "EUR"},
		{Type: store.RecordTransactionPosted, TxID: "tx_000001", IdempotencyKey: "pay-1",
			Currency: "EUR", Entries: []store.Entry{{Account: "alice", Amount: -4000}, {Account: "bob", Amount: 4000}}},
	}
	reversal := func(mut func(*store.Record)) store.Record {
		rec := store.Record{
			Type: store.RecordTransactionReversed, ReversalID: "rev_000001",
			OriginalTxID: "tx_000001", TxID: "tx_000002", IdempotencyKey: "refund-1",
			Currency: "EUR", Amount: 1000,
			Entries: []store.Entry{{Account: "bob", Amount: -1000}, {Account: "alice", Amount: 1000}},
		}
		if mut != nil {
			mut(&rec)
		}
		return rec
	}
	cases := []struct {
		name    string
		records []store.Record
		want    error
	}{
		{"over-refund", append(base, reversal(func(r *store.Record) {
			r.Amount = 4001
			r.Entries = []store.Entry{{Account: "bob", Amount: -4001}, {Account: "alice", Amount: 4001}}
		})), ErrRefundExceedsOriginal},
		{"unknown original", append(base, reversal(func(r *store.Record) {
			r.OriginalTxID = "tx_999999"
		})), ErrUnknownTransaction},
		{"entries not the mirror", append(base, reversal(func(r *store.Record) {
			r.Entries = []store.Entry{{Account: "bob", Amount: -999}, {Account: "alice", Amount: 999}}
		})), nil},
		{"reverse of reversal", append(base, reversal(nil), store.Record{
			Type: store.RecordTransactionReversed, ReversalID: "rev_000002",
			OriginalTxID: "tx_000002", TxID: "tx_000003", IdempotencyKey: "undo",
			Currency: "EUR", Amount: 1000,
			Entries: []store.Entry{{Account: "alice", Amount: -1000}, {Account: "bob", Amount: 1000}},
		}), ErrCannotReverseReversal},
		{"duplicate key", append(base, reversal(nil), reversal(func(r *store.Record) {
			r.ReversalID = "rev_000002"
			r.TxID = "tx_000003"
		})), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "payledger.journal")
			j := openJournal(t, path)
			for _, rec := range tc.records {
				if err := j.Append(rec); err != nil {
					t.Fatal(err)
				}
			}
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			j2 := openJournal(t, path)
			defer j2.Close()
			if _, _, err := Recover(j2); err == nil {
				t.Fatal("Recover should reject this journal")
			} else if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("Recover err = %v, want %v", err, tc.want)
			}
		})
	}
}
