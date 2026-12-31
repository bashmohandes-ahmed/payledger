package ledger

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/fx"
)

var fxT0 = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

// fxLedger: alice + fx-clearing-eur in EUR, bob + fx-clearing-usd
// in USD, clock pinned inside the quote window.
func fxLedger(t *testing.T) *Ledger {
	t.Helper()
	l := New()
	l.now = func() time.Time { return fxT0 }
	for _, acc := range []Account{
		{"alice", "EUR"}, {"fx-clearing-eur", "EUR"},
		{"bob", "USD"}, {"fx-clearing-usd", "USD"},
	} {
		if err := l.OpenAccount(acc.ID, acc.Currency); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

func eurUsdQuote(t *testing.T) fx.Quote {
	t.Helper()
	rate, err := fx.ParseRate("1.085")
	if err != nil {
		t.Fatal(err)
	}
	return fx.Quote{
		ID: "q-eurusd-1", FromCurrency: "EUR", ToCurrency: "USD",
		Rate: rate, Source: "test-feed",
		IssuedAt: fxT0.Add(-time.Second), ExpiresAt: fxT0.Add(time.Minute),
	}
}

func fxRequest(t *testing.T, key string, amount int64) ConvertFXRequest {
	t.Helper()
	return ConvertFXRequest{
		IdempotencyKey: key,
		FromAccountID:  "alice", ToAccountID: "bob",
		ClearingFromID: "fx-clearing-eur", ClearingToID: "fx-clearing-usd",
		AmountMinor: amount, Quote: eurUsdQuote(t),
	}
}

func balance(t *testing.T, l *Ledger, account string) int64 {
	t.Helper()
	b, err := l.Balance(account)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestConvertFXPostsTwoBalancedLegs(t *testing.T) {
	l := fxLedger(t)
	c, dup, err := l.ConvertFX(fxRequest(t, "conv-1", 10000))
	if err != nil || dup {
		t.Fatalf("ConvertFX: dup=%v err=%v", dup, err)
	}
	if c.FromAmountMinor != 10000 || c.ToAmountMinor != 10850 {
		t.Fatalf("amounts = %d -> %d, want 10000 -> 10850",
			c.FromAmountMinor, c.ToAmountMinor)
	}
	if c.Rounding != fx.RoundingHalfUp {
		t.Fatalf("rounding = %q", c.Rounding)
	}
	for account, want := range map[string]int64{
		"alice": -10000, "fx-clearing-eur": 10000,
		"fx-clearing-usd": -10850, "bob": 10850,
	} {
		if got := balance(t, l, account); got != want {
			t.Errorf("%s = %d, want %d", account, got, want)
		}
	}
	// Each leg is a journal transaction in its own currency,
	// summing to zero.
	if len(l.journal) != 2 {
		t.Fatalf("journal has %d transactions, want 2 legs", len(l.journal))
	}
	for _, tx := range l.journal {
		var sum int64
		for _, e := range tx.Entries {
			sum += e.Amount
		}
		if sum != 0 {
			t.Errorf("leg %s (%s) sums to %d", tx.ID, tx.Currency, sum)
		}
	}
	if l.journal[0].Currency != "EUR" || l.journal[1].Currency != "USD" {
		t.Errorf("leg currencies = %s, %s", l.journal[0].Currency, l.journal[1].Currency)
	}
	got, err := l.GetFXConversion(c.ID)
	if err != nil || got.ID != c.ID || got.ToAmountMinor != 10850 {
		t.Fatalf("GetFXConversion = %+v, %v", got, err)
	}
	if _, err := l.GetFXConversion("fx_999999"); !errors.Is(err, ErrUnknownFXConversion) {
		t.Errorf("unknown conversion err = %v", err)
	}
}

func TestConvertFXIdempotentRetryEvenAfterQuoteExpiry(t *testing.T) {
	l := fxLedger(t)
	first, _, err := l.ConvertFX(fxRequest(t, "conv-1", 10000))
	if err != nil {
		t.Fatal(err)
	}
	// Move the clock past expiry: a retry asks about a conversion
	// that already happened, so it still returns the original.
	l.now = func() time.Time { return fxT0.Add(time.Hour) }
	again, dup, err := l.ConvertFX(fxRequest(t, "conv-1", 10000))
	if err != nil || !dup || again.ID != first.ID {
		t.Fatalf("retry: %+v dup=%v err=%v", again, dup, err)
	}
	if got := balance(t, l, "bob"); got != 10850 {
		t.Fatalf("bob double-credited: %d", got)
	}
	// A new conversion at the expired quote is refused.
	if _, _, err := l.ConvertFX(fxRequest(t, "conv-2", 10000)); !errors.Is(err, fx.ErrQuoteExpired) {
		t.Fatalf("expired quote err = %v", err)
	}
}

func TestConvertFXKeyReuseWithDifferentParameters(t *testing.T) {
	l := fxLedger(t)
	if _, _, err := l.ConvertFX(fxRequest(t, "conv-1", 10000)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.ConvertFX(fxRequest(t, "conv-1", 9999)); !errors.Is(err, ErrFXKeyReused) {
		t.Fatalf("different amount err = %v", err)
	}
	req := fxRequest(t, "conv-1", 10000)
	req.Rounding = fx.RoundingFloor
	if _, _, err := l.ConvertFX(req); !errors.Is(err, ErrFXKeyReused) {
		t.Fatalf("different rounding err = %v", err)
	}
	req = fxRequest(t, "conv-1", 10000)
	req.Quote.ID = "q-other"
	if _, _, err := l.ConvertFX(req); !errors.Is(err, ErrFXKeyReused) {
		t.Fatalf("different quote err = %v", err)
	}
}

func TestConvertFXNamespaceCollision(t *testing.T) {
	l := fxLedger(t)
	// A plain posting squatting in the FX namespace.
	if _, _, err := l.Post("fx:conv-1:from", "EUR", []Entry{
		{Account: "alice", Amount: -1}, {Account: "fx-clearing-eur", Amount: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.ConvertFX(fxRequest(t, "conv-1", 10000)); !errors.Is(err, ErrFXKeyReused) {
		t.Fatalf("namespace collision err = %v", err)
	}
}

func TestConvertFXValidation(t *testing.T) {
	l := fxLedger(t)
	if _, _, err := l.ConvertFX(fxRequest(t, "", 10000)); !errors.Is(err, ErrEmptyIdempotencyKey) {
		t.Errorf("empty key err = %v", err)
	}
	if _, _, err := l.ConvertFX(fxRequest(t, "k", 0)); !errors.Is(err, fx.ErrInvalidAmount) {
		t.Errorf("zero amount err = %v", err)
	}
	// Same-account shapes.
	for name, mutate := range map[string]func(*ConvertFXRequest){
		"clearing-from = payer": func(r *ConvertFXRequest) { r.ClearingFromID = "alice" },
		"clearing-to = payee":   func(r *ConvertFXRequest) { r.ClearingToID = "bob" },
		"payer = payee":         func(r *ConvertFXRequest) { r.ToAccountID = "alice" },
	} {
		req := fxRequest(t, "k-"+name, 10000)
		mutate(&req)
		if _, _, err := l.ConvertFX(req); !errors.Is(err, ErrFXSameAccount) {
			t.Errorf("%s err = %v", name, err)
		}
	}
	// Unknown and wrong-currency accounts.
	req := fxRequest(t, "k-unknown", 10000)
	req.ToAccountID = "nobody"
	if _, _, err := l.ConvertFX(req); !errors.Is(err, ErrUnknownAccount) {
		t.Errorf("unknown account err = %v", err)
	}
	req = fxRequest(t, "k-currency", 10000)
	req.ClearingToID = "fx-clearing-eur" // EUR account in the USD leg
	req.ClearingFromID = "alice"         // keep distinctness from masking it
	req.FromAccountID = "fx-clearing-usd"
	if _, _, err := l.ConvertFX(req); err == nil {
		t.Errorf("wrong-currency accounts accepted")
	}
	// Nothing moved through any of the failures.
	for _, account := range []string{"alice", "bob", "fx-clearing-eur", "fx-clearing-usd"} {
		if got := balance(t, l, account); got != 0 {
			t.Errorf("%s = %d after failed conversions, want 0", account, got)
		}
	}
}

func TestConvertFXHeldFundsGuard(t *testing.T) {
	l := fxLedger(t)
	// Fund alice, then reserve most of it with a hold.
	if _, _, err := l.Post("fund", "EUR", []Entry{
		{Account: "fx-clearing-eur", Amount: -20000}, {Account: "alice", Amount: 20000},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.ReserveHold(ReserveHoldRequest{
		IdempotencyKey: "hold-1", AccountID: "alice",
		DestinationID: "fx-clearing-eur", Amount: 15000,
	}); err != nil {
		t.Fatal(err)
	}
	// Available is 5000; converting 10000 would spend held funds.
	if _, _, err := l.ConvertFX(fxRequest(t, "conv-1", 10000)); !errors.Is(err, ErrInsufficientAvailable) {
		t.Fatalf("held-funds err = %v", err)
	}
	if _, _, err := l.ConvertFX(fxRequest(t, "conv-2", 5000)); err != nil {
		t.Fatalf("converting available amount: %v", err)
	}
}

func TestConvertFXConcurrentConservation(t *testing.T) {
	l := fxLedger(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := "conv-" + string(rune('a'+i))
			if _, _, err := l.ConvertFX(fxRequest(t, key, 1000)); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	// 20 × (1000 EUR -> 1085 USD).
	for account, want := range map[string]int64{
		"alice": -20000, "fx-clearing-eur": 20000,
		"fx-clearing-usd": -21700, "bob": 21700,
	} {
		if got := balance(t, l, account); got != want {
			t.Errorf("%s = %d, want %d", account, got, want)
		}
	}
}
