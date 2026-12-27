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
	accounts     map[string]string
	keys         map[string]string // idempotency key -> tx id
	balances     map[string]int64
	holds        map[string]*ledger.Hold
	holdKeys     map[string]string // reserve key -> hold id
	reversals    map[string]*ledger.Reversal
	reversalKeys map[string]string // reversal key -> reversal id
}

func newFakeTarget() *fakeTarget {
	return &fakeTarget{
		accounts:     map[string]string{},
		keys:         map[string]string{},
		balances:     map[string]int64{},
		holds:        map[string]*ledger.Hold{},
		holdKeys:     map[string]string{},
		reversals:    map[string]*ledger.Reversal{},
		reversalKeys: map[string]string{},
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

func (f *fakeTarget) ReserveHoldImported(_ context.Context, h ledger.Hold) (bool, error) {
	if _, ok := f.holdKeys[h.IdempotencyKey]; ok {
		return true, nil
	}
	hold := h
	f.holds[h.ID] = &hold
	f.holdKeys[h.IdempotencyKey] = h.ID
	return false, nil
}

func (f *fakeTarget) CaptureHoldImported(_ context.Context, holdID, captureKey, txID string, amount int64, at time.Time) (bool, error) {
	h, ok := f.holds[holdID]
	if !ok {
		return false, ledger.ErrUnknownHold
	}
	if h.State == ledger.HoldCaptured {
		return true, nil
	}
	if h.State != ledger.HoldActive {
		return false, ledger.ErrHoldNotActive
	}
	h.State = ledger.HoldCaptured
	h.CapturedAmount = amount
	h.CaptureKey = captureKey
	h.CaptureTxID = txID
	h.SettledAt = &at
	f.balances[h.AccountID] -= amount
	f.balances[h.DestinationID] += amount
	return false, nil
}

func (f *fakeTarget) SettleHoldImported(_ context.Context, holdID string, state ledger.HoldState, at time.Time) (bool, error) {
	h, ok := f.holds[holdID]
	if !ok {
		return false, ledger.ErrUnknownHold
	}
	if h.State == state {
		return true, nil
	}
	if h.State != ledger.HoldActive {
		return false, ledger.ErrHoldNotActive
	}
	h.State = state
	h.SettledAt = &at
	return false, nil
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

// A journal with holds imports holds too: reserve, partial capture
// and release keep their IDs and outcomes, balances reflect the
// capture, and re-import is a no-op.
func TestImportJournalWithHolds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	l := ledger.NewWithJournal(j)
	for _, id := range []string{"external", "alice", "bob"} {
		if err := l.OpenAccount(id, "EUR"); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := l.Post("fund-1", "EUR", []ledger.Entry{
		{Account: "external", Amount: -10000}, {Account: "alice", Amount: 10000},
	}); err != nil {
		t.Fatal(err)
	}
	h1, _, err := l.ReserveHold(ledger.ReserveHoldRequest{
		IdempotencyKey: "auth-1", AccountID: "alice", DestinationID: "bob", Amount: 4000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := l.CaptureHold(h1.ID, "cap-1", 1500); err != nil {
		t.Fatal(err)
	}
	h2, _, err := l.ReserveHold(ledger.ReserveHoldRequest{
		IdempotencyKey: "auth-2", AccountID: "alice", DestinationID: "bob", Amount: 2000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.ReleaseHold(h2.ID); err != nil {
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
	if rep.HoldsPlanned != 2 || rep.HoldsAdded != 2 || rep.HoldsDup != 0 || rep.HoldSettlements != 2 {
		t.Fatalf("hold import report = %+v", rep)
	}
	if target.balances["alice"] != 8500 || target.balances["bob"] != 1500 {
		t.Fatalf("balances after hold import = %v", target.balances)
	}
	if got := target.holds[h1.ID]; got == nil || got.State != ledger.HoldCaptured ||
		got.CapturedAmount != 1500 || got.CaptureTxID != "tx_000002" {
		t.Fatalf("imported captured hold = %+v", got)
	}
	if got := target.holds[h2.ID]; got == nil || got.State != ledger.HoldReleased {
		t.Fatalf("imported released hold = %+v", got)
	}

	rep, err = ImportJournal(context.Background(), openJournal(t, path), target, ImportOptions{})
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if rep.HoldsAdded != 0 || rep.HoldsDup != 2 {
		t.Fatalf("re-import report = %+v", rep)
	}
	if target.balances["bob"] != 1500 {
		t.Fatalf("re-import moved money: %v", target.balances)
	}

	// Dry run counts holds without a target.
	rep, err = ImportJournal(context.Background(), openJournal(t, path), nil, ImportOptions{DryRun: true})
	if err != nil || rep.HoldsPlanned != 2 || rep.HoldSettlements != 2 {
		t.Fatalf("dry run = %+v, %v", rep, err)
	}
}

func (f *fakeTarget) ReverseTransactionImported(_ context.Context, r ledger.Reversal) (bool, error) {
	if _, ok := f.reversalKeys[r.IdempotencyKey]; ok {
		return true, nil
	}
	reversal := r
	f.reversals[r.ID] = &reversal
	f.reversalKeys[r.IdempotencyKey] = r.ID
	for _, e := range r.Entries {
		f.balances[e.Account] += e.Amount
	}
	return false, nil
}
