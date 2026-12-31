package ledger

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

// Fee charges survive restart exactly like postings, holds and
// reversals: balances, the charge record with its rule snapshot,
// and idempotent-retry recognition all come back, and new charges
// continue the ID sequence instead of reissuing it.
func TestRecoverPreservesFeeCharges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j := openJournal(t, path)
	l := NewWithJournal(j)
	for _, id := range []string{"alice", "bob", "platform-fees"} {
		if err := l.OpenAccount(id, "EUR"); err != nil {
			t.Fatal(err)
		}
	}
	first := charge(t, l, "pay-1", 10000, eurRule()) // fee 280
	free := charge(t, l, "pay-2", 500, FeeRule{Currency: "EUR"})
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	j2 := openJournal(t, path)
	defer j2.Close()
	l2, res, err := Recover(j2)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	// 3 accounts + 2 fee charges.
	if res.Applied != 5 || res.Truncated {
		t.Fatalf("replay = %+v, want 5 applied", res)
	}
	for account, want := range map[string]int64{
		"alice": -10280 - 500, "bob": 10000 + 500, "platform-fees": 280,
	} {
		if b, _ := l2.Balance(account); b != want {
			t.Fatalf("%s after recover = %d, want %d", account, b, want)
		}
	}
	got, err := l2.GetFeeCharge(first.ID)
	if err != nil || got.Fee != 280 || got.Rule != eurRule().normalized() ||
		got.TransactionID != first.TransactionID || len(got.Entries) != 3 {
		t.Fatalf("recovered charge = %+v, %v", got, err)
	}
	gotFree, err := l2.GetFeeCharge(free.ID)
	if err != nil || gotFree.Fee != 0 || len(gotFree.Entries) != 2 {
		t.Fatalf("recovered zero-fee charge = %+v, %v", gotFree, err)
	}
	// Retry after restart is still a duplicate, not a second fee.
	if again, dup, err := l2.PostWithFee(PostWithFeeRequest{
		IdempotencyKey: "pay-1", PayerID: "alice", PayeeID: "bob",
		FeeAccountID: "platform-fees", Principal: 10000, Rule: eurRule(),
	}); err != nil || !dup || again.ID != first.ID {
		t.Fatalf("retry after recover: %+v dup=%v err=%v", again, dup, err)
	}
	if b, _ := l2.Balance("platform-fees"); b != 280 {
		t.Fatalf("fee double-charged after recover: platform-fees=%d", b)
	}
	// Key reuse with different parameters is still a conflict.
	if _, _, err := l2.PostWithFee(PostWithFeeRequest{
		IdempotencyKey: "pay-1", PayerID: "alice", PayeeID: "bob",
		FeeAccountID: "platform-fees", Principal: 9999, Rule: eurRule(),
	}); !errors.Is(err, ErrFeeKeyReused) {
		t.Fatalf("key reuse after recover err = %v, want ErrFeeKeyReused", err)
	}
	// New charges continue both sequences.
	next := charge(t, l2, "pay-3", 10000, eurRule())
	if next.ID != "fee_000003" || next.TransactionID != "tx_000003" {
		t.Fatalf("ids after recover = %s/%s, want fee_000003/tx_000003", next.ID, next.TransactionID)
	}
}

// A journal failure during a fee charge leaves balances, the
// charge index and idempotency exactly as they were, so the client
// can retry with the same key.
func TestFeeJournalFailureLeavesStateUnchanged(t *testing.T) {
	boom := errors.New("disk on fire")
	l := feeLedger(t)
	l.wal = failingJournal{err: boom}
	if _, _, err := l.PostWithFee(PostWithFeeRequest{
		IdempotencyKey: "pay-1", PayerID: "alice", PayeeID: "bob",
		FeeAccountID: "platform-fees", Principal: 10000, Rule: eurRule(),
	}); !errors.Is(err, boom) {
		t.Fatalf("charge err = %v, want wrapped boom", err)
	}
	for _, account := range []string{"alice", "bob", "platform-fees"} {
		if b, _ := l.Balance(account); b != 0 {
			t.Fatalf("failed charge moved money: %s=%d", account, b)
		}
	}
	if l.JournalLen() != 0 {
		t.Fatalf("failed charge journaled a transaction")
	}
	l.wal = nil
	c := charge(t, l, "pay-1", 10000, eurRule()) // same key succeeds as new
	if c.ID != "fee_000001" {
		t.Fatalf("charge id after failed charge = %s, want fee_000001", c.ID)
	}
}

// Recovery re-checks the fee invariants, including recomputing the
// fee from the recorded rule: a journal whose fee does not match
// its rule, whose entries are not the fee entries, or that charges
// a fee to a same/unknown/wrong-currency account is corrupt in a
// way the CRC did not catch, and recovery must fail loudly.
func TestRecoverRejectsBadFeeRecords(t *testing.T) {
	base := []store.Record{
		{Type: store.RecordAccountOpened, AccountID: "alice", Currency: "EUR"},
		{Type: store.RecordAccountOpened, AccountID: "bob", Currency: "EUR"},
		{Type: store.RecordAccountOpened, AccountID: "platform-fees", Currency: "EUR"},
		{Type: store.RecordAccountOpened, AccountID: "carol", Currency: "USD"},
	}
	feeRec := func(mut func(*store.Record)) store.Record {
		rec := store.Record{
			Type: store.RecordTransactionWithFee, FeeChargeID: "fee_000001",
			AccountID: "alice", DestinationID: "bob", FeeAccountID: "platform-fees",
			TxID: "tx_000001", IdempotencyKey: "pay-1", Currency: "EUR",
			Amount: 10000, FeeAmount: 280,
			FeeRule: &store.FeeRule{BasisPoints: 250, FixedMinor: 30, Rounding: "half_up"},
			Entries: []store.Entry{
				{Account: "alice", Amount: -10280},
				{Account: "bob", Amount: 10000},
				{Account: "platform-fees", Amount: 280},
			},
		}
		if mut != nil {
			mut(&rec)
		}
		return rec
	}
	cases := []struct {
		name    string
		records []store.Record
		want    error // nil = any error
	}{
		{"fee does not match rule", append(base, feeRec(func(r *store.Record) {
			r.FeeAmount = 279
			r.Entries[0].Amount = -10279
			r.Entries[2].Amount = 279
		})), nil},
		{"entries not the fee entries", append(base, feeRec(func(r *store.Record) {
			r.Entries[2].Amount = 281
			r.Entries[0].Amount = -10281
		})), nil},
		{"hidden fee: payee shorted instead", append(base, feeRec(func(r *store.Record) {
			// The exact shape Day 9 forbids: fee taken out of the
			// principal with no fee entry at all.
			r.Entries = []store.Entry{
				{Account: "alice", Amount: -10000},
				{Account: "bob", Amount: 9720},
				{Account: "platform-fees", Amount: 280},
			}
		})), nil},
		{"unknown fee account", append(base, feeRec(func(r *store.Record) {
			r.FeeAccountID = "nobody"
			r.Entries[2].Account = "nobody"
		})), ErrUnknownAccount},
		{"fee account wrong currency", append(base, feeRec(func(r *store.Record) {
			r.FeeAccountID = "carol"
			r.Entries[2].Account = "carol"
		})), ErrCurrencyMismatch},
		{"fee account is payer", append(base, feeRec(func(r *store.Record) {
			r.FeeAccountID = "alice"
		})), ErrFeeSameAccount},
		{"invalid rule in journal", append(base, feeRec(func(r *store.Record) {
			r.FeeRule.BasisPoints = -250
		})), ErrInvalidFeeRule},
		{"missing rule", append(base, feeRec(func(r *store.Record) {
			r.FeeRule = nil
		})), nil},
		{"duplicate key", append(base, feeRec(nil), feeRec(func(r *store.Record) {
			r.FeeChargeID = "fee_000002"
			r.TxID = "tx_000002"
		})), nil},
		{"zero fee with a fee entry", append(base, feeRec(func(r *store.Record) {
			r.FeeRule = &store.FeeRule{Rounding: "half_up"}
			r.FeeAmount = 0
			r.Entries = []store.Entry{
				{Account: "alice", Amount: -10000},
				{Account: "bob", Amount: 10000},
				{Account: "platform-fees", Amount: 0},
			}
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
				t.Fatalf("Recover accepted a bad fee journal")
			} else if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("Recover err = %v, want %v", err, tc.want)
			}
		})
	}
}
