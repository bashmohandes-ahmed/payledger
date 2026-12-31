package ledger

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

// FX conversions survive restart like fees: balances, the
// conversion with its quote snapshot, and idempotent-retry
// recognition all come back, and ID sequences continue.
func TestRecoverPreservesFXConversions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j := openJournal(t, path)
	l := NewWithJournal(j)
	l.now = func() time.Time { return fxT0 }
	for _, acc := range []Account{
		{"alice", "EUR"}, {"fx-clearing-eur", "EUR"},
		{"bob", "USD"}, {"fx-clearing-usd", "USD"},
	} {
		if err := l.OpenAccount(acc.ID, acc.Currency); err != nil {
			t.Fatal(err)
		}
	}
	first, _, err := l.ConvertFX(fxRequest(t, "conv-1", 10000))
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
	if res.Applied != 5 || res.Truncated { // 4 accounts + 1 conversion
		t.Fatalf("replay = %+v, want 5 applied", res)
	}
	for account, want := range map[string]int64{
		"alice": -10000, "fx-clearing-eur": 10000,
		"fx-clearing-usd": -10850, "bob": 10850,
	} {
		if got := balance(t, l2, account); got != want {
			t.Errorf("%s after recover = %d, want %d", account, got, want)
		}
	}
	got, err := l2.GetFXConversion(first.ID)
	if err != nil || got.ToAmountMinor != 10850 ||
		got.Quote.Rate.Numerator() != "217" ||
		got.Quote.Rate.Denominator() != "200" ||
		got.FromTxID != first.FromTxID || got.ToTxID != first.ToTxID {
		t.Fatalf("recovered conversion = %+v, %v", got, err)
	}
	// Retry after restart (quote long expired by wall clock) is a
	// duplicate, not a second conversion.
	l2.now = func() time.Time { return fxT0.Add(24 * time.Hour) }
	if again, dup, err := l2.ConvertFX(fxRequest(t, "conv-1", 10000)); err != nil || !dup || again.ID != first.ID {
		t.Fatalf("retry after recover: %+v dup=%v err=%v", again, dup, err)
	}
	if got := balance(t, l2, "bob"); got != 10850 {
		t.Fatalf("bob double-credited after recover: %d", got)
	}
}

// Recovery recomputes the converted amount from the recorded rate
// snapshot: a journal whose amount or legs do not match its quote
// is corrupt in a way the CRC did not catch, and recovery must
// fail loudly rather than rebuild wrong balances.
func TestRecoverRejectsBadFXRecords(t *testing.T) {
	base := []store.Record{
		{Type: store.RecordAccountOpened, AccountID: "alice", Currency: "EUR"},
		{Type: store.RecordAccountOpened, AccountID: "fx-clearing-eur", Currency: "EUR"},
		{Type: store.RecordAccountOpened, AccountID: "bob", Currency: "USD"},
		{Type: store.RecordAccountOpened, AccountID: "fx-clearing-usd", Currency: "USD"},
		{Type: store.RecordAccountOpened, AccountID: "carol", Currency: "EUR"},
	}
	issued := fxT0.Add(-time.Second)
	expires := fxT0.Add(time.Minute)
	fxRec := func(mut func(*store.Record)) store.Record {
		rec := store.Record{
			Type: store.RecordTransactionWithFX, FXConversionID: "fx_000001",
			AccountID: "alice", DestinationID: "bob",
			ClearingFromID: "fx-clearing-eur", ClearingToID: "fx-clearing-usd",
			TxID: "tx_000001", SecondTxID: "tx_000002",
			IdempotencyKey: "conv-1", Currency: "EUR", ToCurrency: "USD",
			Amount: 10000, ConvertedAmount: 10850,
			QuoteID: "q-1", QuoteSource: "test-feed",
			RateNumerator: "217", RateDenominator: "200",
			Rounding:       "half_up",
			QuoteIssuedAt:  &issued,
			QuoteExpiresAt: &expires,
			Entries: []store.Entry{
				{Account: "alice", Amount: -10000},
				{Account: "fx-clearing-eur", Amount: 10000},
			},
			ToEntries: []store.Entry{
				{Account: "fx-clearing-usd", Amount: -10850},
				{Account: "bob", Amount: 10850},
			},
			Timestamp: fxT0,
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
		{"converted amount does not match rate", append(base, fxRec(func(r *store.Record) {
			r.ConvertedAmount = 10851
			r.ToEntries[0].Amount = -10851
			r.ToEntries[1].Amount = 10851
		})), nil},
		{"to-leg shorted payee", append(base, fxRec(func(r *store.Record) {
			r.ToEntries[1].Amount = 10800
			r.ToEntries[0].Amount = -10800
		})), nil},
		{"from-leg does not debit payer in full", append(base, fxRec(func(r *store.Record) {
			r.Entries[0].Amount = -9900
			r.Entries[1].Amount = 9900
		})), nil},
		{"clearing-from is payer", append(base, fxRec(func(r *store.Record) {
			r.ClearingFromID = "alice"
		})), ErrFXSameAccount},
		{"unknown clearing account", append(base, fxRec(func(r *store.Record) {
			r.ClearingToID = "nobody"
			r.ToEntries[0].Account = "nobody"
		})), ErrUnknownAccount},
		{"clearing account wrong currency", append(base, fxRec(func(r *store.Record) {
			r.ClearingToID = "carol"
			r.ToEntries[0].Account = "carol"
		})), ErrCurrencyMismatch},
		{"invalid rate snapshot", append(base, fxRec(func(r *store.Record) {
			r.RateNumerator = "0"
		})), nil},
		{"missing quote times", append(base, fxRec(func(r *store.Record) {
			r.QuoteExpiresAt = nil
		})), nil},
		{"duplicate key", append(base, fxRec(nil), fxRec(func(r *store.Record) {
			r.FXConversionID = "fx_000002"
			r.TxID = "tx_000003"
			r.SecondTxID = "tx_000004"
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
				t.Fatalf("Recover accepted a bad FX journal")
			} else if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("Recover err = %v, want %v", err, tc.want)
			}
		})
	}
}
