package pgstore

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

// A journal with refunds imports them too: partial and
// full-remaining reversals keep their IDs, link and reason,
// balances reflect the money back, and re-import is a no-op.
func TestImportJournalWithReversals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	l := ledger.NewWithJournal(j)
	for _, id := range []string{"alice", "bob"} {
		if err := l.OpenAccount(id, "EUR"); err != nil {
			t.Fatal(err)
		}
	}
	payTx, _, err := l.Post("pay-1", "EUR", []ledger.Entry{
		{Account: "alice", Amount: -4000}, {Account: "bob", Amount: 4000},
	})
	if err != nil {
		t.Fatal(err)
	}
	first, _, err := l.ReverseTransaction(ledger.ReverseTransactionRequest{
		IdempotencyKey: "refund-1", OriginalTransactionID: payTx, Amount: 1500,
		Reason: "item returned",
	})
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := l.ReverseTransaction(ledger.ReverseTransactionRequest{
		IdempotencyKey: "refund-2", OriginalTransactionID: payTx, Amount: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	target := newFakeTarget()
	rep, err := ImportJournal(context.Background(), openJournal(t, path), target, ImportOptions{})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if rep.ReversalsPlanned != 2 || rep.ReversalsAdded != 2 || rep.ReversalsDup != 0 {
		t.Fatalf("reversal import report = %+v", rep)
	}
	if target.balances["alice"] != 0 || target.balances["bob"] != 0 {
		t.Fatalf("balances after reversal import = %v, want both 0 (fully refunded)", target.balances)
	}
	if got := target.reversals[first.Reversal.ID]; got == nil ||
		got.OriginalTransactionID != payTx || got.Amount != 1500 || got.Reason != "item returned" {
		t.Fatalf("imported first reversal = %+v", got)
	}
	if got := target.reversals[second.Reversal.ID]; got == nil ||
		got.Amount != 2500 || !got.FullRemaining {
		t.Fatalf("imported full-remaining reversal = %+v", got)
	}

	rep, err = ImportJournal(context.Background(), openJournal(t, path), target, ImportOptions{})
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if rep.ReversalsAdded != 0 || rep.ReversalsDup != 2 {
		t.Fatalf("re-import report = %+v", rep)
	}
	if target.balances["bob"] != 0 {
		t.Fatalf("re-import moved money: %v", target.balances)
	}

	// Dry run counts reversals without a target.
	rep, err = ImportJournal(context.Background(), openJournal(t, path), nil, ImportOptions{DryRun: true})
	if err != nil || rep.ReversalsPlanned != 2 {
		t.Fatalf("dry run = %+v, %v", rep, err)
	}
}

// PlanImport validates reversal records as a sequence, mirroring
// ledger recovery: a journal that would not recover must not
// import either.
func TestPlanImportRejectsBadReversals(t *testing.T) {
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
		})), ledger.ErrRefundExceedsOriginal},
		{"cumulative over-refund", append(base, reversal(nil), reversal(func(r *store.Record) {
			r.ReversalID = "rev_000002"
			r.TxID = "tx_000003"
			r.IdempotencyKey = "refund-2"
			r.Amount = 3001
			r.Entries = []store.Entry{{Account: "bob", Amount: -3001}, {Account: "alice", Amount: 3001}}
		})), ledger.ErrRefundExceedsOriginal},
		{"unknown original", append(base, reversal(func(r *store.Record) {
			r.OriginalTxID = "tx_999999"
		})), ledger.ErrUnknownTransaction},
		{"reverse of reversal", append(base, reversal(nil), store.Record{
			Type: store.RecordTransactionReversed, ReversalID: "rev_000002",
			OriginalTxID: "tx_000002", TxID: "tx_000003", IdempotencyKey: "undo",
			Currency: "EUR", Amount: 1000,
			Entries: []store.Entry{{Account: "alice", Amount: -1000}, {Account: "bob", Amount: 1000}},
		}), ledger.ErrCannotReverseReversal},
		{"entries not the mirror", append(base, reversal(func(r *store.Record) {
			r.Entries = []store.Entry{{Account: "bob", Amount: -999}, {Account: "alice", Amount: 999}}
		})), nil},
		{"duplicate reversal key", append(base, reversal(nil), reversal(func(r *store.Record) {
			r.ReversalID = "rev_000002"
			r.TxID = "tx_000003"
		})), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := PlanImport(tc.records)
			if err == nil {
				t.Fatal("expected error")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}
