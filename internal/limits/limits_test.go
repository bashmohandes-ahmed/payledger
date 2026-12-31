package limits

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

func engineWith(t *testing.T, rule Rule) *Engine {
	t.Helper()
	e := NewEngine()
	if err := e.SetRule(rule); err != nil {
		t.Fatalf("SetRule: %v", err)
	}
	return e
}

func req(key string, amount int64, at time.Time) Request {
	return Request{Key: key, AccountID: "acc-1", Currency: "USD", AmountMinor: amount, At: at}
}

func TestNoRuleAllows(t *testing.T) {
	d, err := NewEngine().Evaluate(req("k1", 10_000_000, t0))
	if err != nil || d.Outcome != Allow {
		t.Fatalf("got %+v, %v", d, err)
	}
}

func TestSingleCapDeniesAboveAllowsAt(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD", MaxSingleMinor: 1000})
	d, _ := e.Evaluate(req("k1", 1000, t0))
	if d.Outcome != Allow {
		t.Fatalf("at cap: %+v", d)
	}
	d, _ = e.Evaluate(req("k2", 1001, t0))
	if d.Outcome != Deny || d.Reasons[0] != ReasonSingleCap {
		t.Fatalf("above cap: %+v", d)
	}
}

func TestHoldAboveThresholdAndDenyBeatsHold(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD",
		MaxSingleMinor: 10_000, HoldAboveMinor: 5_000})
	d, _ := e.Evaluate(req("k1", 4_999, t0))
	if d.Outcome != Allow {
		t.Fatalf("below hold: %+v", d)
	}
	d, _ = e.Evaluate(req("k2", 5_000, t0))
	if d.Outcome != Hold || d.ReviewID == "" || d.Reasons[0] != ReasonHoldAbove {
		t.Fatalf("at hold threshold: %+v", d)
	}
	d, _ = e.Evaluate(req("k3", 10_001, t0))
	if d.Outcome != Deny {
		t.Fatalf("deny must beat hold: %+v", d)
	}
}

func TestVelocityCountSlidingWindow(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD",
		Window: time.Hour, MaxCount: 3})
	for i := 0; i < 3; i++ {
		d, _ := e.Evaluate(req(string(rune('a'+i)), 100, t0.Add(time.Duration(i)*time.Minute)))
		if d.Outcome != Allow {
			t.Fatalf("attempt %d: %+v", i, d)
		}
	}
	d, _ := e.Evaluate(req("k4", 100, t0.Add(3*time.Minute)))
	if d.Outcome != Deny || d.Reasons[0] != ReasonVelocityCnt {
		t.Fatalf("4th in window: %+v", d)
	}
	// Exactly one window after the first attempt, it stops counting.
	d, _ = e.Evaluate(req("k5", 100, t0.Add(time.Hour)))
	if d.Outcome != Allow {
		t.Fatalf("after window slides: %+v", d)
	}
}

func TestVelocityAmountCap(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD",
		Window: time.Hour, MaxAmountMinor: 1000})
	d, _ := e.Evaluate(req("k1", 600, t0))
	if d.Outcome != Allow {
		t.Fatalf("first: %+v", d)
	}
	d, _ = e.Evaluate(req("k2", 400, t0.Add(time.Minute)))
	if d.Outcome != Allow {
		t.Fatalf("exactly at amount cap: %+v", d)
	}
	d, _ = e.Evaluate(req("k3", 1, t0.Add(2*time.Minute)))
	if d.Outcome != Deny || d.Reasons[0] != ReasonVelocityAmt {
		t.Fatalf("one over: %+v", d)
	}
}

func TestVelocityAmountOverflowCannotWrapUnderCap(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD",
		Window: time.Hour, MaxAmountMinor: math.MaxInt64 - 10})
	d, _ := e.Evaluate(req("k1", math.MaxInt64-20, t0))
	if d.Outcome != Allow {
		t.Fatalf("huge but under cap: %+v", d)
	}
	d, _ = e.Evaluate(req("k2", 100, t0.Add(time.Minute)))
	if d.Outcome != Deny {
		t.Fatalf("sum would overflow; must deny, got %+v", d)
	}
}

func TestDeniedAttemptsDoNotExtendWindow(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD",
		Window: time.Hour, MaxCount: 1})
	e.Evaluate(req("k1", 100, t0))
	for i := 0; i < 5; i++ {
		d, _ := e.Evaluate(req(string(rune('b'+i)), 100, t0.Add(30*time.Minute)))
		if d.Outcome != Deny {
			t.Fatalf("retry %d: %+v", i, d)
		}
	}
	// Retries were not recorded, so one hour after the original the
	// account is free again despite the retry storm.
	d, _ := e.Evaluate(req("k9", 100, t0.Add(time.Hour)))
	if d.Outcome != Allow {
		t.Fatalf("after window: %+v", d)
	}
}

func TestHeldAttemptsCountTowardVelocity(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD",
		HoldAboveMinor: 500, Window: time.Hour, MaxAmountMinor: 1000})
	d, _ := e.Evaluate(req("k1", 600, t0))
	if d.Outcome != Hold {
		t.Fatalf("held: %+v", d)
	}
	d, _ = e.Evaluate(req("k2", 500, t0.Add(time.Minute)))
	if d.Outcome != Deny {
		t.Fatalf("held exposure must count: %+v", d)
	}
}

func TestRejectReleasesReservationApproveKeepsIt(t *testing.T) {
	rule := Rule{AccountID: "acc-1", Currency: "USD",
		HoldAboveMinor: 500, Window: time.Hour, MaxAmountMinor: 1000}
	e := engineWith(t, rule)
	d, _ := e.Evaluate(req("k1", 900, t0))
	if _, err := e.Resolve(d.ReviewID, false, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	d2, _ := e.Evaluate(req("k2", 900, t0.Add(2*time.Minute)))
	if d2.Outcome != Hold {
		t.Fatalf("after reject, budget freed: %+v", d2)
	}
	if _, err := e.Resolve(d2.ReviewID, true, t0.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	d3, _ := e.Evaluate(req("k3", 200, t0.Add(4*time.Minute)))
	if d3.Outcome != Deny {
		t.Fatalf("approved money still counts: %+v", d3)
	}
}

func TestReviewExpiryReleasesAndRefusesResolve(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD",
		HoldAboveMinor: 500, Window: time.Hour, MaxAmountMinor: 1000,
		ReviewTTL: 10 * time.Minute})
	d, _ := e.Evaluate(req("k1", 900, t0))
	item, err := e.Resolve(d.ReviewID, true, t0.Add(10*time.Minute))
	if !errors.Is(err, ErrReviewExpired) || item.State != ReviewExpired {
		t.Fatalf("resolve at expiry: %+v, %v", item, err)
	}
	d2, _ := e.Evaluate(req("k2", 900, t0.Add(11*time.Minute)))
	if d2.Outcome != Hold {
		t.Fatalf("expired reservation released: %+v", d2)
	}
}

func TestResolveUnknownAndDoubleResolve(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD", HoldAboveMinor: 500})
	if _, err := e.Resolve("rev-99", true, t0); !errors.Is(err, ErrUnknownReview) {
		t.Fatalf("unknown: %v", err)
	}
	d, _ := e.Evaluate(req("k1", 600, t0))
	if _, err := e.Resolve(d.ReviewID, true, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Resolve(d.ReviewID, true, t0); !errors.Is(err, ErrReviewResolved) {
		t.Fatalf("double resolve: %v", err)
	}
}

func TestPendingReviewsOldestFirstAndExpirySweep(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD",
		HoldAboveMinor: 500, ReviewTTL: time.Hour})
	e.Evaluate(req("k1", 600, t0))
	e.Evaluate(req("k2", 700, t0.Add(time.Minute)))
	pending := e.PendingReviews("acc-1", t0.Add(2*time.Minute))
	if len(pending) != 2 || pending[0].AmountMinor != 600 {
		t.Fatalf("pending: %+v", pending)
	}
	if got := e.PendingReviews("acc-1", t0.Add(2*time.Hour)); len(got) != 0 {
		t.Fatalf("expired must leave queue: %+v", got)
	}
	if got := e.PendingReviews("other", t0); len(got) != 0 {
		t.Fatalf("other account: %+v", got)
	}
}

func TestIdempotentRetryReturnsOriginalDecision(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD",
		Window: time.Hour, MaxCount: 1})
	d1, _ := e.Evaluate(req("k1", 100, t0))
	d2, err := e.Evaluate(req("k1", 100, t0.Add(time.Minute)))
	if err != nil || d1.Outcome != d2.Outcome {
		t.Fatalf("retry: %+v vs %+v, %v", d1, d2, err)
	}
	// The retry recorded nothing: still exactly one slot used, and
	// a different key is denied by the count cap.
	d3, _ := e.Evaluate(req("k2", 100, t0.Add(2*time.Minute)))
	if d3.Outcome != Deny {
		t.Fatalf("cap still full: %+v", d3)
	}
	if _, err := e.Evaluate(req("k1", 200, t0)); !errors.Is(err, ErrKeyReused) {
		t.Fatalf("key reuse with different amount: %v", err)
	}
}

func TestHeldRetryDoesNotDuplicateReview(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD", HoldAboveMinor: 500})
	d1, _ := e.Evaluate(req("k1", 600, t0))
	d2, _ := e.Evaluate(req("k1", 600, t0.Add(time.Minute)))
	if d1.ReviewID != d2.ReviewID || len(e.PendingReviews("acc-1", t0)) != 1 {
		t.Fatalf("duplicate review: %+v %+v", d1, d2)
	}
}

func TestInvalidRulesAndRequests(t *testing.T) {
	e := NewEngine()
	bad := []Rule{
		{AccountID: "", Currency: "USD"},
		{AccountID: "a", Currency: "usd"},
		{AccountID: "a", Currency: "USD", MaxSingleMinor: -1},
		{AccountID: "a", Currency: "USD", MaxCount: 3},       // no window
		{AccountID: "a", Currency: "USD", MaxAmountMinor: 5}, // no window
		{AccountID: "a", Currency: "USD", HoldAboveMinor: 10, MaxSingleMinor: 5},
	}
	for i, r := range bad {
		if err := e.SetRule(r); !errors.Is(err, ErrInvalidRule) {
			t.Errorf("rule %d: %v", i, err)
		}
	}
	e2 := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD", MaxSingleMinor: 100})
	if _, err := e2.Evaluate(req("", 50, t0)); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("empty key: %v", err)
	}
	if _, err := e2.Evaluate(req("k", 0, t0)); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("zero amount: %v", err)
	}
	if _, err := e2.Evaluate(req("k", 50, time.Time{})); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("zero time: %v", err)
	}
	eur := req("k", 50, t0)
	eur.Currency = "EUR"
	if _, err := e2.Evaluate(eur); !errors.Is(err, ErrCurrencyMismatch) {
		t.Errorf("currency mismatch: %v", err)
	}
}

func TestConcurrentEvaluationsRespectCountCap(t *testing.T) {
	e := engineWith(t, Rule{AccountID: "acc-1", Currency: "USD",
		Window: time.Hour, MaxCount: 10})
	var wg sync.WaitGroup
	outcomes := make(chan Outcome, 50)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			d, err := e.Evaluate(Request{
				Key:       string(rune('A'+i%26)) + string(rune('a'+i/26)),
				AccountID: "acc-1", Currency: "USD", AmountMinor: 100, At: t0,
			})
			if err == nil {
				outcomes <- d.Outcome
			}
		}(i)
	}
	wg.Wait()
	close(outcomes)
	allowed := 0
	for o := range outcomes {
		if o == Allow {
			allowed++
		}
	}
	if allowed != 10 {
		t.Fatalf("exactly cap-many may pass concurrently, got %d", allowed)
	}
}
