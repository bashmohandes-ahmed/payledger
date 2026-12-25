package ledger

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// funded returns a ledger where alice has 100.00 EUR posted (funded
// from an external account that is allowed to go negative) and bob
// is the merchant destination.
func funded(t *testing.T) *Ledger {
	t.Helper()
	l := New()
	for _, id := range []string{"external", "alice", "bob"} {
		if err := l.OpenAccount(id, "EUR"); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := l.Post("fund-1", "EUR", []Entry{{"external", -10000}, {"alice", 10000}}); err != nil {
		t.Fatal(err)
	}
	return l
}

func reserve(t *testing.T, l *Ledger, key string, amount int64) Hold {
	t.Helper()
	h, dup, err := l.ReserveHold(ReserveHoldRequest{
		IdempotencyKey: key, AccountID: "alice", DestinationID: "bob", Amount: amount,
	})
	if err != nil || dup {
		t.Fatalf("ReserveHold(%s, %d): dup=%v err=%v", key, amount, dup, err)
	}
	return h
}

func TestHoldLifecycleFullCapture(t *testing.T) {
	l := funded(t)
	h := reserve(t, l, "auth-1", 4000)
	if h.State != HoldActive || h.Currency != "EUR" || h.Amount != 4000 {
		t.Fatalf("hold = %+v", h)
	}
	// Posted unchanged, available down by the reservation.
	b, err := l.Balances("alice")
	if err != nil || b.Posted != 10000 || b.Held != 4000 || b.Available != 6000 {
		t.Fatalf("balances after reserve = %+v, %v", b, err)
	}
	captured, txID, dup, err := l.CaptureHold(h.ID, "cap-1", 0) // 0 = full
	if err != nil || dup || txID == "" {
		t.Fatalf("CaptureHold: tx=%s dup=%v err=%v", txID, dup, err)
	}
	if captured.State != HoldCaptured || captured.CapturedAmount != 4000 || captured.CaptureTxID != txID {
		t.Fatalf("captured hold = %+v", captured)
	}
	if b, _ := l.Balances("alice"); b.Posted != 6000 || b.Held != 0 || b.Available != 6000 {
		t.Fatalf("alice after capture = %+v", b)
	}
	if b, _ := l.Balance("bob"); b != 4000 {
		t.Fatalf("bob posted = %d, want 4000 (capture moved real money)", b)
	}
	if l.JournalLen() != 2 { // funding + capture transaction
		t.Fatalf("journal len = %d, want 2", l.JournalLen())
	}
}

func TestPartialCaptureReleasesRemainder(t *testing.T) {
	l := funded(t)
	h := reserve(t, l, "auth-1", 4000)
	captured, _, _, err := l.CaptureHold(h.ID, "cap-1", 1500)
	if err != nil {
		t.Fatal(err)
	}
	if captured.CapturedAmount != 1500 || captured.State != HoldCaptured {
		t.Fatalf("captured = %+v", captured)
	}
	// The uncaptured 2500 is available again immediately; no second
	// capture can take it through this hold.
	if b, _ := l.Balances("alice"); b.Posted != 8500 || b.Held != 0 || b.Available != 8500 {
		t.Fatalf("alice after partial capture = %+v", b)
	}
	if _, _, _, err := l.CaptureHold(h.ID, "cap-2", 2500); !errors.Is(err, ErrHoldNotActive) {
		t.Fatalf("second capture err = %v, want ErrHoldNotActive", err)
	}
}

func TestReleaseFreesFundsAndIsIdempotent(t *testing.T) {
	l := funded(t)
	h := reserve(t, l, "auth-1", 9000)
	released, dup, err := l.ReleaseHold(h.ID)
	if err != nil || dup || released.State != HoldReleased {
		t.Fatalf("ReleaseHold = %+v dup=%v err=%v", released, dup, err)
	}
	if b, _ := l.Balances("alice"); b.Available != 10000 || b.Held != 0 {
		t.Fatalf("alice after release = %+v", b)
	}
	if _, dup, err := l.ReleaseHold(h.ID); err != nil || !dup {
		t.Fatalf("re-release dup=%v err=%v, want idempotent duplicate", dup, err)
	}
	if _, _, _, err := l.CaptureHold(h.ID, "cap-1", 0); !errors.Is(err, ErrHoldNotActive) {
		t.Fatalf("capture after release err = %v", err)
	}
}

func TestReserveExceedingAvailableRejected(t *testing.T) {
	l := funded(t)
	reserve(t, l, "auth-1", 7000)
	// Posted is 10000 but only 3000 is available: the reservation,
	// not the posted balance, is what a second hold must respect.
	if _, _, err := l.ReserveHold(ReserveHoldRequest{
		IdempotencyKey: "auth-2", AccountID: "alice", DestinationID: "bob", Amount: 3001,
	}); !errors.Is(err, ErrInsufficientAvailable) {
		t.Fatalf("over-reserve err = %v, want ErrInsufficientAvailable", err)
	}
	reserve(t, l, "auth-3", 3000) // exactly the remainder fits
	if b, _ := l.Balances("alice"); b.Available != 0 || b.Held != 10000 {
		t.Fatalf("alice fully held = %+v", b)
	}
}

func TestHoldIdempotentReserveAndCapture(t *testing.T) {
	l := funded(t)
	h := reserve(t, l, "auth-1", 4000)
	again, dup, err := l.ReserveHold(ReserveHoldRequest{
		IdempotencyKey: "auth-1", AccountID: "alice", DestinationID: "bob", Amount: 4000,
	})
	if err != nil || !dup || again.ID != h.ID {
		t.Fatalf("reserve retry = %+v dup=%v err=%v", again, dup, err)
	}
	if b, _ := l.Balances("alice"); b.Held != 4000 {
		t.Fatalf("retry reserved twice: %+v", b)
	}
	_, tx1, _, err := l.CaptureHold(h.ID, "cap-1", 1000)
	if err != nil {
		t.Fatal(err)
	}
	_, tx2, dup, err := l.CaptureHold(h.ID, "cap-1", 1000)
	if err != nil || !dup || tx2 != tx1 {
		t.Fatalf("capture retry tx=%s dup=%v err=%v, want %s duplicate", tx2, dup, err, tx1)
	}
	if b, _ := l.Balance("bob"); b != 1000 {
		t.Fatalf("bob = %d, want 1000 (captured once)", b)
	}
	// Same hold, different capture key: a conflict, not a retry.
	if _, _, _, err := l.CaptureHold(h.ID, "cap-other", 1000); !errors.Is(err, ErrHoldNotActive) {
		t.Fatalf("capture with new key err = %v", err)
	}
	if _, _, err := l.ReleaseHold(h.ID); !errors.Is(err, ErrHoldNotActive) {
		t.Fatalf("release after capture err = %v", err)
	}
	// A capture key identifies one capture: reusing it on another
	// hold is refused even though that hold is still active.
	other := reserve(t, l, "auth-2", 500)
	if _, _, _, err := l.CaptureHold(other.ID, "cap-1", 0); !errors.Is(err, ErrCaptureKeyReused) {
		t.Fatalf("capture key reuse err = %v, want ErrCaptureKeyReused", err)
	}
}

func TestHoldValidation(t *testing.T) {
	l := funded(t)
	_ = l.OpenAccount("carol", "USD")
	cases := []struct {
		name string
		req  ReserveHoldRequest
		want error
	}{
		{"no key", ReserveHoldRequest{AccountID: "alice", DestinationID: "bob", Amount: 1}, ErrEmptyIdempotencyKey},
		{"zero amount", ReserveHoldRequest{IdempotencyKey: "k", AccountID: "alice", DestinationID: "bob"}, ErrInvalidHoldAmount},
		{"negative amount", ReserveHoldRequest{IdempotencyKey: "k", AccountID: "alice", DestinationID: "bob", Amount: -5}, ErrInvalidHoldAmount},
		{"same account", ReserveHoldRequest{IdempotencyKey: "k", AccountID: "alice", DestinationID: "alice", Amount: 1}, ErrHoldSameAccount},
		{"unknown source", ReserveHoldRequest{IdempotencyKey: "k", AccountID: "ghost", DestinationID: "bob", Amount: 1}, ErrUnknownAccount},
		{"unknown destination", ReserveHoldRequest{IdempotencyKey: "k", AccountID: "alice", DestinationID: "ghost", Amount: 1}, ErrUnknownAccount},
		{"currency mismatch", ReserveHoldRequest{IdempotencyKey: "k", AccountID: "alice", DestinationID: "carol", Amount: 1}, ErrCurrencyMismatch},
	}
	for _, tc := range cases {
		if _, _, err := l.ReserveHold(tc.req); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
	past := time.Now().Add(-time.Hour)
	if _, _, err := l.ReserveHold(ReserveHoldRequest{
		IdempotencyKey: "k", AccountID: "alice", DestinationID: "bob", Amount: 1, ExpiresAt: &past,
	}); !errors.Is(err, ErrHoldExpiryInPast) {
		t.Errorf("past expiry err = %v", err)
	}
	h := reserve(t, l, "auth-1", 1000)
	if _, _, _, err := l.CaptureHold(h.ID, "cap", 1001); !errors.Is(err, ErrCaptureExceedsHold) {
		t.Errorf("over-capture err = %v", err)
	}
	if _, _, _, err := l.CaptureHold(h.ID, "", 0); !errors.Is(err, ErrEmptyIdempotencyKey) {
		t.Errorf("capture without key err = %v", err)
	}
	if _, err := l.GetHold("hold_999999"); !errors.Is(err, ErrUnknownHold) {
		t.Errorf("unknown hold err = %v", err)
	}
	if _, _, err := l.ReleaseHold("hold_999999"); !errors.Is(err, ErrUnknownHold) {
		t.Errorf("release unknown err = %v", err)
	}
}

func TestHoldExpiryFreesFunds(t *testing.T) {
	l := funded(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	expires := now.Add(time.Hour)
	h, _, err := l.ReserveHold(ReserveHoldRequest{
		IdempotencyKey: "auth-1", AccountID: "alice", DestinationID: "bob",
		Amount: 8000, ExpiresAt: &expires,
	})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := l.Balances("alice"); b.Available != 2000 {
		t.Fatalf("before expiry available = %d", b.Available)
	}
	now = now.Add(2 * time.Hour) // past expiry; lazy materialisation
	if b, _ := l.Balances("alice"); b.Held != 0 || b.Available != 10000 {
		t.Fatalf("after expiry = %+v, want funds freed", b)
	}
	got, err := l.GetHold(h.ID)
	if err != nil || got.State != HoldExpired || got.SettledAt == nil {
		t.Fatalf("expired hold = %+v, %v", got, err)
	}
	if _, _, _, err := l.CaptureHold(h.ID, "cap-1", 0); !errors.Is(err, ErrHoldNotActive) {
		t.Fatalf("capture after expiry err = %v", err)
	}
	// Sweep counts only newly expired holds.
	h2, _, err := l.ReserveHold(ReserveHoldRequest{
		IdempotencyKey: "auth-2", AccountID: "alice", DestinationID: "bob",
		Amount: 100, ExpiresAt: func() *time.Time { v := now.Add(time.Minute); return &v }(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = h2
	now = now.Add(time.Hour)
	if n, err := l.ExpireHolds(); err != nil || n != 1 {
		t.Fatalf("ExpireHolds = %d, %v; want 1", n, err)
	}
	if n, err := l.ExpireHolds(); err != nil || n != 0 {
		t.Fatalf("second ExpireHolds = %d, %v; want 0", n, err)
	}
}

// A direct posting must not spend reserved funds; a credit is fine,
// and once the hold settles the same posting goes through.
func TestPostCannotSpendHeldFunds(t *testing.T) {
	l := funded(t)
	h := reserve(t, l, "auth-1", 8000)
	if _, _, err := l.Post("spend-1", "EUR", []Entry{{"alice", -3000}, {"bob", 3000}}); !errors.Is(err, ErrInsufficientAvailable) {
		t.Fatalf("posting into held funds err = %v", err)
	}
	if _, _, err := l.Post("spend-2", "EUR", []Entry{{"alice", -2000}, {"bob", 2000}}); err != nil {
		t.Fatalf("posting the available part: %v", err)
	}
	if _, _, err := l.ReleaseHold(h.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.Post("spend-3", "EUR", []Entry{{"alice", -8000}, {"bob", 8000}}); err != nil {
		t.Fatalf("posting after release: %v", err)
	}
}

// 50 concurrent reservations of 300 against 10000 available: exactly
// 33 fit (9900), the rest are refused, and held never exceeds posted.
func TestConcurrentHoldsNeverOverReserve(t *testing.T) {
	l := funded(t)
	var wg sync.WaitGroup
	results := make(chan error, 50)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := l.ReserveHold(ReserveHoldRequest{
				IdempotencyKey: fmt.Sprintf("auth-%d", i),
				AccountID:      "alice", DestinationID: "bob", Amount: 300,
			})
			results <- err
		}(i)
	}
	wg.Wait()
	close(results)
	ok, refused := 0, 0
	for err := range results {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrInsufficientAvailable):
			refused++
		default:
			t.Fatalf("unexpected reserve error: %v", err)
		}
	}
	if ok != 33 || refused != 17 {
		t.Fatalf("reserved %d, refused %d; want 33/17", ok, refused)
	}
	if b, _ := l.Balances("alice"); b.Held != 9900 || b.Available != 100 {
		t.Fatalf("alice after concurrent holds = %+v", b)
	}
}
