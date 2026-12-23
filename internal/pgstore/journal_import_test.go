package pgstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

// fakeTarget is an in-memory ImportTarget with the same idempotency
// semantics as the Postgres store, so import behaviour (including
// re-import) is testable without a database.
type fakeTarget struct {
	accounts map[string]string
	keys     map[string]string // idempotency key -> tx id
	balances map[string]int64
}

func newFakeTarget() *fakeTarget {
	return &fakeTarget{
		accounts: map[string]string{},
		keys:     map[string]string{},
		balances: map[string]int64{},
	}
}

func (f *fakeTarget) EnsureAccount(_ context.Context, id, currency string) (bool, error) {
	if existing, ok := f.accounts[id]; ok {
		if existing != currency {
			return false, ledger.ErrCurrencyMismatch
		}
		return false, nil
	}
	f.accounts[id] = currency
	return true, nil
}

func (f *fakeTarget) PostImported(_ context.Context, id, key, _ string, entries []ledger.Entry, _ time.Time) (string, bool, error) {
	if existing, ok := f.keys[key]; ok {
		return existing, true, nil
	}
	f.keys[key] = id
	for _, e := range entries {
		f.balances[e.Account] += e.Amount
	}
	return id, false, nil
}

// writeJournal builds a real Day 2 journal through the ledger, exactly
// as production would have written it: two accounts, two postings.
func writeJournal(t *testing.T, path string) {
	t.Helper()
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
	if _, _, err := l.Post("pay-123", "EUR", []ledger.Entry{
		{Account: "alice", Amount: -2500}, {Account: "bob", Amount: 2500},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.Post("pay-124", "EUR", []ledger.Entry{
		{Account: "bob", Amount: -500}, {Account: "alice", Amount: 500},
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
}

func openJournal(t *testing.T, path string) *store.Journal {
	t.Helper()
	j, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	return j
}

func TestImportJournalDryRunWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	writeJournal(t, path)

	rep, err := ImportJournal(context.Background(), openJournal(t, path), nil, ImportOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if rep.Records != 4 || rep.AccountsPlanned != 2 || rep.TransactionsSeen != 2 {
		t.Fatalf("dry-run report = %+v", rep)
	}
	if rep.AccountsCreated != 0 || rep.TransactionsAdded != 0 || !rep.DryRun {
		t.Fatalf("dry run must not write: %+v", rep)
	}
}

func TestImportJournalIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	writeJournal(t, path)
	target := newFakeTarget()

	rep, err := ImportJournal(context.Background(), openJournal(t, path), target, ImportOptions{})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if rep.AccountsCreated != 2 || rep.TransactionsAdded != 2 || rep.TransactionsDup != 0 {
		t.Fatalf("first import = %+v", rep)
	}
	if target.balances["alice"] != -2000 || target.balances["bob"] != 2000 {
		t.Fatalf("balances after import = %v, want alice=-2000 bob=2000", target.balances)
	}
	// Journal-era IDs are preserved.
	if target.keys["pay-123"] != "tx_000001" {
		t.Fatalf("pay-123 imported as %q, want tx_000001", target.keys["pay-123"])
	}

	// Second run over the same journal: everything already present,
	// balances unchanged. This is what makes a retried import safe.
	rep, err = ImportJournal(context.Background(), openJournal(t, path), target, ImportOptions{})
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if rep.AccountsCreated != 0 || rep.AccountsExisting != 2 ||
		rep.TransactionsAdded != 0 || rep.TransactionsDup != 2 {
		t.Fatalf("second import = %+v", rep)
	}
	if target.balances["bob"] != 2000 {
		t.Fatalf("re-import moved money: %v", target.balances)
	}
}

func TestImportJournalReportsTornTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	writeJournal(t, path)
	// Simulate a crash mid-write after the last acknowledged record.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"v":1,"crc":123,"data":{"type":"transact`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	target := newFakeTarget()
	rep, err := ImportJournal(context.Background(), openJournal(t, path), target, ImportOptions{})
	if err != nil {
		t.Fatalf("import with torn tail: %v", err)
	}
	if !rep.TruncatedTail {
		t.Fatalf("torn tail not reported: %+v", rep)
	}
	if rep.TransactionsAdded != 2 || target.balances["bob"] != 2000 {
		t.Fatalf("valid prefix must still import: %+v balances=%v", rep, target.balances)
	}
}

func TestPlanImportRejectsBadJournals(t *testing.T) {
	account := store.Record{Type: store.RecordAccountOpened, AccountID: "alice", Currency: "EUR"}
	cases := []struct {
		name    string
		records []store.Record
		want    error
	}{
		{
			"posting before account opened",
			[]store.Record{
				account,
				{Type: store.RecordTransactionPosted, TxID: "tx_1", IdempotencyKey: "k", Currency: "EUR",
					Entries: []store.Entry{{Account: "alice", Amount: -1}, {Account: "ghost", Amount: 1}}},
			},
			ledger.ErrUnknownAccount,
		},
		{
			"unbalanced",
			[]store.Record{
				account,
				{Type: store.RecordAccountOpened, AccountID: "bob", Currency: "EUR"},
				{Type: store.RecordTransactionPosted, TxID: "tx_1", IdempotencyKey: "k", Currency: "EUR",
					Entries: []store.Entry{{Account: "alice", Amount: -100}, {Account: "bob", Amount: 99}}},
			},
			ledger.ErrUnbalanced,
		},
		{
			"duplicate key in journal",
			[]store.Record{
				account,
				{Type: store.RecordAccountOpened, AccountID: "bob", Currency: "EUR"},
				{Type: store.RecordTransactionPosted, TxID: "tx_1", IdempotencyKey: "k", Currency: "EUR",
					Entries: []store.Entry{{Account: "alice", Amount: -1}, {Account: "bob", Amount: 1}}},
				{Type: store.RecordTransactionPosted, TxID: "tx_2", IdempotencyKey: "k", Currency: "EUR",
					Entries: []store.Entry{{Account: "alice", Amount: -1}, {Account: "bob", Amount: 1}}},
			},
			nil, // any error; message names the key
		},
		{
			"unknown record type",
			[]store.Record{{Type: "account_closed", AccountID: "alice"}},
			nil,
		},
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
