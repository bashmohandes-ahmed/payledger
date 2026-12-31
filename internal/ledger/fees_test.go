package ledger

import (
	"errors"
	"math"
	"sync"
	"testing"
)

// feeLedger is alice (payer), bob (payee) and platform-fees, all
// EUR, plus a USD account for currency-mismatch cases.
func feeLedger(t *testing.T) *Ledger {
	t.Helper()
	l := New()
	for _, acc := range []Account{
		{"alice", "EUR"}, {"bob", "EUR"}, {"platform-fees", "EUR"}, {"carol", "USD"},
	} {
		if err := l.OpenAccount(acc.ID, acc.Currency); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

func eurRule() FeeRule {
	// 2.5% + 30 minor units: the shape of a card-processing fee.
	return FeeRule{Currency: "EUR", BasisPoints: 250, FixedMinor: 30}
}

func charge(t *testing.T, l *Ledger, key string, principal int64, rule FeeRule) FeeCharge {
	t.Helper()
	c, dup, err := l.PostWithFee(PostWithFeeRequest{
		IdempotencyKey: key, PayerID: "alice", PayeeID: "bob",
		FeeAccountID: "platform-fees", Principal: principal, Rule: rule,
	})
	if err != nil || dup {
		t.Fatalf("PostWithFee(%s): dup=%v err=%v", key, dup, err)
	}
	return c
}

func TestCalculateFeeBasisPointsAndFixed(t *testing.T) {
	cases := []struct {
		name      string
		principal int64
		rule      FeeRule
		want      int64
	}{
		{"pure percentage exact", 10000, FeeRule{Currency: "EUR", BasisPoints: 250}, 250},
		{"percentage plus fixed", 10000, eurRule(), 280},
		{"pure fixed", 500, FeeRule{Currency: "EUR", FixedMinor: 99}, 99},
		{"zero rule", 10000, FeeRule{Currency: "EUR"}, 0},
		{"100 percent", 1234, FeeRule{Currency: "EUR", BasisPoints: 10000}, 1234},
		{"one bp of a large principal", 1000000, FeeRule{Currency: "EUR", BasisPoints: 1}, 100},
		{"fixed ignores principal size", 1, FeeRule{Currency: "EUR", FixedMinor: 30}, 30},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CalculateFee(tc.principal, tc.rule)
			if err != nil || got != tc.want {
				t.Fatalf("CalculateFee(%d, %+v) = %d, %v; want %d", tc.principal, tc.rule, got, err, tc.want)
			}
		})
	}
}

// Rounding is where fee maths quietly steals or gives away cents,
// so the boundaries are pinned exactly: just below half, exactly
// half, just above half, and a fraction that is not a half at all.
// Principal 1000 at 15bp is exactly 1.5 minor units; at 14bp, 1.4;
// at 16bp, 1.6. Principal 1 at 1bp is 0.0001 — a fraction every
// mode but ceil rounds to nothing.
func TestCalculateFeeRoundingBoundaries(t *testing.T) {
	cases := []struct {
		name      string
		principal int64
		bps       int64
		mode      RoundingMode
		want      int64
	}{
		{"half-up below half", 1000, 14, RoundingHalfUp, 1},
		{"half-up exactly half rounds up", 1000, 15, RoundingHalfUp, 2},
		{"half-up above half", 1000, 16, RoundingHalfUp, 2},
		{"half-up is the default", 1000, 15, "", 2},
		{"half-up tiny fraction to zero", 1, 1, RoundingHalfUp, 0},
		{"half-up just under half a unit", 9999, 1, RoundingHalfUp, 1}, // 0.9999 -> 1
		{"floor exactly half truncates", 1000, 15, RoundingFloor, 1},
		{"floor just under a unit", 9999, 1, RoundingFloor, 0},
		{"floor exact stays", 10000, 250, RoundingFloor, 250},
		{"ceil any fraction rounds up", 1, 1, RoundingCeil, 1},
		{"ceil below half rounds up", 1000, 14, RoundingCeil, 2},
		{"ceil exact does not add", 10000, 250, RoundingCeil, 250},
		{"ceil zero percentage stays zero", 10000, 0, RoundingCeil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule := FeeRule{Currency: "EUR", BasisPoints: tc.bps, Rounding: tc.mode}
			got, err := CalculateFee(tc.principal, rule)
			if err != nil || got != tc.want {
				t.Fatalf("CalculateFee(%d, %dbp %q) = %d, %v; want %d",
					tc.principal, tc.bps, tc.mode, got, err, tc.want)
			}
		})
	}
}

func TestCalculateFeeCaps(t *testing.T) {
	cases := []struct {
		name string
		rule FeeRule
		want int64
	}{
		// Principal is 10000 throughout: 250bp = 250.
		{"minimum binds", FeeRule{Currency: "EUR", BasisPoints: 10, MinMinor: 50}, 50},
		{"minimum does not bind above it", FeeRule{Currency: "EUR", BasisPoints: 250, MinMinor: 50}, 250},
		{"minimum lifts a zero fee", FeeRule{Currency: "EUR", MinMinor: 25}, 25},
		{"maximum binds", FeeRule{Currency: "EUR", BasisPoints: 250, MaxMinor: 100}, 100},
		{"maximum does not bind below it", FeeRule{Currency: "EUR", BasisPoints: 250, MaxMinor: 1000}, 250},
		{"both clamps, fee between them", FeeRule{Currency: "EUR", BasisPoints: 250, MinMinor: 100, MaxMinor: 1000}, 250},
		{"min equals max pins the fee", FeeRule{Currency: "EUR", BasisPoints: 250, MinMinor: 75, MaxMinor: 75}, 75},
		{"caps apply to percentage plus fixed", FeeRule{Currency: "EUR", BasisPoints: 250, FixedMinor: 30, MaxMinor: 200}, 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CalculateFee(10000, tc.rule)
			if err != nil || got != tc.want {
				t.Fatalf("CalculateFee(10000, %+v) = %d, %v; want %d", tc.rule, got, err, tc.want)
			}
		})
	}
}

func TestFeeRuleValidation(t *testing.T) {
	bad := []struct {
		name string
		rule FeeRule
	}{
		{"negative bps", FeeRule{Currency: "EUR", BasisPoints: -1}},
		{"bps over 100 percent", FeeRule{Currency: "EUR", BasisPoints: MaxBasisPoints + 1}},
		{"negative fixed", FeeRule{Currency: "EUR", FixedMinor: -30}},
		{"negative minimum", FeeRule{Currency: "EUR", MinMinor: -1}},
		{"negative maximum", FeeRule{Currency: "EUR", MaxMinor: -1}},
		{"minimum above maximum", FeeRule{Currency: "EUR", MinMinor: 100, MaxMinor: 50}},
		{"unknown rounding", FeeRule{Currency: "EUR", Rounding: "bankers"}},
		{"missing currency", FeeRule{BasisPoints: 250}},
		{"lowercase currency", FeeRule{Currency: "eur", BasisPoints: 250}},
		{"unsupported currency", FeeRule{Currency: "XXX", BasisPoints: 250}},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.rule.Validate(); !errors.Is(err, ErrInvalidFeeRule) {
				t.Fatalf("Validate(%+v) = %v, want ErrInvalidFeeRule", tc.rule, err)
			}
			if _, err := CalculateFee(10000, tc.rule); !errors.Is(err, ErrInvalidFeeRule) {
				t.Fatalf("CalculateFee with bad rule = %v, want ErrInvalidFeeRule", err)
			}
		})
	}
	for _, principal := range []int64{0, -1, math.MinInt64} {
		if _, err := CalculateFee(principal, eurRule()); !errors.Is(err, ErrInvalidFeePrincipal) {
			t.Fatalf("CalculateFee(%d) err = %v, want ErrInvalidFeePrincipal", principal, err)
		}
	}
}

// Overflow must be refused, never wrapped: a wrapped payer debit
// would credit the payer. The percentage product itself is exact
// at the top of int64 (big arithmetic), a maximum clamp rescues a
// huge fixed fee, and principal+fee is checked before posting.
func TestCalculateFeeOverflow(t *testing.T) {
	// 100% of MaxInt64 is MaxInt64 exactly — no overflow in the
	// product, and the fee itself fits.
	fee, err := CalculateFee(math.MaxInt64, FeeRule{Currency: "EUR", BasisPoints: 10000})
	if err != nil || fee != math.MaxInt64 {
		t.Fatalf("100%% of MaxInt64 = %d, %v", fee, err)
	}
	// Half of MaxInt64, half-up: (MaxInt64*5000)/10000 = MaxInt64/2
	// exactly (MaxInt64 is odd, so .5 rounds up).
	fee, err = CalculateFee(math.MaxInt64, FeeRule{Currency: "EUR", BasisPoints: 5000})
	if err != nil || fee != math.MaxInt64/2+1 {
		t.Fatalf("50%% of MaxInt64 = %d, %v; want %d", fee, err, math.MaxInt64/2+1)
	}
	// A fixed fee at the top of int64 plus any percentage overflows
	// the fee itself.
	if _, err := CalculateFee(10000, FeeRule{
		Currency: "EUR", BasisPoints: 250, FixedMinor: math.MaxInt64,
	}); !errors.Is(err, ErrFeeOverflow) {
		t.Fatalf("huge fixed + percentage err = %v, want ErrFeeOverflow", err)
	}
	// But the same rule capped by a maximum simply charges the cap:
	// clamps apply before the range check.
	fee, err = CalculateFee(10000, FeeRule{
		Currency: "EUR", FixedMinor: math.MaxInt64, MaxMinor: 500,
	})
	if err != nil || fee != 500 {
		t.Fatalf("capped huge fixed = %d, %v; want 500", fee, err)
	}
	// Posting principal+fee past MaxInt64 is refused and moves
	// nothing.
	l := feeLedger(t)
	if _, _, err := l.PostWithFee(PostWithFeeRequest{
		IdempotencyKey: "too-big", PayerID: "alice", PayeeID: "bob",
		FeeAccountID: "platform-fees", Principal: math.MaxInt64,
		Rule: FeeRule{Currency: "EUR", FixedMinor: 1},
	}); !errors.Is(err, ErrFeeOverflow) {
		t.Fatalf("principal+fee overflow err = %v, want ErrFeeOverflow", err)
	}
	if b, _ := l.Balance("alice"); b != 0 {
		t.Fatalf("overflow moved money: alice=%d", b)
	}
	if l.JournalLen() != 0 {
		t.Fatalf("overflow journaled a transaction")
	}
}

// The headline behaviour: payer debited principal+fee, payee
// credited the full principal, fee account credited the fee as its
// own entry, entries summing to zero.
func TestPostWithFeeExplicitEntries(t *testing.T) {
	l := feeLedger(t)
	c := charge(t, l, "pay-1", 10000, eurRule()) // fee 280

	if c.Fee != 280 || c.Principal != 10000 || c.Total != 10280 {
		t.Fatalf("charge = %+v, want principal 10000 fee 280 total 10280", c)
	}
	if c.Rule.Rounding != RoundingHalfUp {
		t.Fatalf("recorded rounding = %q, want resolved default %q", c.Rule.Rounding, RoundingHalfUp)
	}
	want := []Entry{
		{Account: "alice", Amount: -10280},
		{Account: "bob", Amount: 10000},
		{Account: "platform-fees", Amount: 280},
	}
	if len(c.Entries) != len(want) {
		t.Fatalf("entries = %+v, want %+v", c.Entries, want)
	}
	var sum int64
	for i, e := range c.Entries {
		if e != want[i] {
			t.Fatalf("entry %d = %+v, want %+v", i, e, want[i])
		}
		sum += e.Amount
	}
	if sum != 0 {
		t.Fatalf("entries sum to %d, want 0 (money conserved)", sum)
	}
	for account, wantBal := range map[string]int64{
		"alice": -10280, "bob": 10000, "platform-fees": 280,
	} {
		if b, _ := l.Balance(account); b != wantBal {
			t.Fatalf("%s balance = %d, want %d", account, b, wantBal)
		}
	}
	// The charge is retrievable and its transaction is in the
	// journal under the namespaced key.
	got, err := l.GetFeeCharge(c.ID)
	if err != nil || got.ID != c.ID || got.TransactionID != c.TransactionID {
		t.Fatalf("GetFeeCharge = %+v, %v", got, err)
	}
	view, err := l.GetTransaction(c.TransactionID)
	if err != nil || view.Transaction.IdempotencyKey != FeeTxKey("pay-1") {
		t.Fatalf("fee transaction = %+v, %v", view.Transaction, err)
	}
	if _, err := l.GetFeeCharge("fee_999999"); !errors.Is(err, ErrUnknownFeeCharge) {
		t.Fatalf("unknown charge err = %v, want ErrUnknownFeeCharge", err)
	}
}

// A zero fee posts exactly two entries — no zero-amount fee line —
// and the charge still records Fee == 0 explicitly.
func TestPostWithFeeZeroFeeHasNoFeeEntry(t *testing.T) {
	for _, tc := range []struct {
		name string
		rule FeeRule
	}{
		{"zero rule", FeeRule{Currency: "EUR"}},
		{"percentage rounds to zero", FeeRule{Currency: "EUR", BasisPoints: 1, Rounding: RoundingFloor}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := feeLedger(t)
			c := charge(t, l, "free-1", 100, tc.rule)
			if c.Fee != 0 || c.Total != 100 {
				t.Fatalf("charge = %+v, want fee 0 total 100", c)
			}
			if len(c.Entries) != 2 {
				t.Fatalf("entries = %+v, want exactly the two principal entries", c.Entries)
			}
			for _, e := range c.Entries {
				if e.Amount == 0 || e.Account == "platform-fees" {
					t.Fatalf("zero-fee transaction carries a fee entry: %+v", c.Entries)
				}
			}
			if b, _ := l.Balance("platform-fees"); b != 0 {
				t.Fatalf("fee account balance = %d, want 0", b)
			}
			if b, _ := l.Balance("bob"); b != 100 {
				t.Fatalf("bob balance = %d, want full principal 100", b)
			}
		})
	}
}

func TestPostWithFeeIdempotentRetryNeverDoubleCharges(t *testing.T) {
	l := feeLedger(t)
	first := charge(t, l, "pay-1", 10000, eurRule())

	again, dup, err := l.PostWithFee(PostWithFeeRequest{
		IdempotencyKey: "pay-1", PayerID: "alice", PayeeID: "bob",
		FeeAccountID: "platform-fees", Principal: 10000, Rule: eurRule(),
	})
	if err != nil || !dup || again.ID != first.ID || again.TransactionID != first.TransactionID {
		t.Fatalf("retry = %+v dup=%v err=%v, want original charge", again, dup, err)
	}
	// Spelling the default rounding out is the same request, not a
	// conflict.
	explicit := eurRule()
	explicit.Rounding = RoundingHalfUp
	if _, dup, err := l.PostWithFee(PostWithFeeRequest{
		IdempotencyKey: "pay-1", PayerID: "alice", PayeeID: "bob",
		FeeAccountID: "platform-fees", Principal: 10000, Rule: explicit,
	}); err != nil || !dup {
		t.Fatalf("retry with explicit default rounding: dup=%v err=%v", dup, err)
	}
	if b, _ := l.Balance("platform-fees"); b != 280 {
		t.Fatalf("fee charged more than once: platform-fees=%d, want 280", b)
	}
	if l.JournalLen() != 1 {
		t.Fatalf("journal has %d transactions, want 1", l.JournalLen())
	}

	// Same key, different parameters: a conflict, in every
	// dimension that decides where money goes.
	for _, mutate := range []func(*PostWithFeeRequest){
		func(r *PostWithFeeRequest) { r.Principal = 9999 },
		func(r *PostWithFeeRequest) { r.Rule.BasisPoints = 300 },
		func(r *PostWithFeeRequest) { r.Rule.Rounding = RoundingFloor },
		func(r *PostWithFeeRequest) { r.PayeeID = "platform-fees"; r.FeeAccountID = "bob" },
	} {
		req := PostWithFeeRequest{
			IdempotencyKey: "pay-1", PayerID: "alice", PayeeID: "bob",
			FeeAccountID: "platform-fees", Principal: 10000, Rule: eurRule(),
		}
		mutate(&req)
		if _, _, err := l.PostWithFee(req); !errors.Is(err, ErrFeeKeyReused) {
			t.Fatalf("key reuse %+v err = %v, want ErrFeeKeyReused", req, err)
		}
	}
}

func TestPostWithFeeAccountValidation(t *testing.T) {
	l := feeLedger(t)
	base := PostWithFeeRequest{
		IdempotencyKey: "pay-1", PayerID: "alice", PayeeID: "bob",
		FeeAccountID: "platform-fees", Principal: 10000, Rule: eurRule(),
	}
	cases := []struct {
		name   string
		mutate func(*PostWithFeeRequest)
		want   error
	}{
		{"unknown payer", func(r *PostWithFeeRequest) { r.PayerID = "nobody" }, ErrUnknownAccount},
		{"unknown payee", func(r *PostWithFeeRequest) { r.PayeeID = "nobody" }, ErrUnknownAccount},
		{"unknown fee account", func(r *PostWithFeeRequest) { r.FeeAccountID = "nobody" }, ErrUnknownAccount},
		{"fee account wrong currency", func(r *PostWithFeeRequest) { r.FeeAccountID = "carol" }, ErrCurrencyMismatch},
		{"payer wrong currency", func(r *PostWithFeeRequest) { r.PayerID = "carol" }, ErrCurrencyMismatch},
		{"rule currency matches no account", func(r *PostWithFeeRequest) { r.Rule.Currency = "USD" }, ErrCurrencyMismatch},
		{"fee account is payer", func(r *PostWithFeeRequest) { r.FeeAccountID = "alice" }, ErrFeeSameAccount},
		{"fee account is payee", func(r *PostWithFeeRequest) { r.FeeAccountID = "bob" }, ErrFeeSameAccount},
		{"payer is payee", func(r *PostWithFeeRequest) { r.PayeeID = "alice" }, ErrFeeSameAccount},
		{"zero principal", func(r *PostWithFeeRequest) { r.Principal = 0 }, ErrInvalidFeePrincipal},
		{"negative principal", func(r *PostWithFeeRequest) { r.Principal = -100 }, ErrInvalidFeePrincipal},
		{"empty key", func(r *PostWithFeeRequest) { r.IdempotencyKey = "" }, ErrEmptyIdempotencyKey},
		{"invalid rule", func(r *PostWithFeeRequest) { r.Rule.BasisPoints = -5 }, ErrInvalidFeeRule},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := base
			tc.mutate(&req)
			if _, _, err := l.PostWithFee(req); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	// Even a zero fee validates the fee account: a misconfigured
	// rule must fail on the first transaction, not the first
	// non-zero one.
	req := base
	req.FeeAccountID = "nobody"
	req.Rule = FeeRule{Currency: "EUR"}
	if _, _, err := l.PostWithFee(req); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("zero fee with unknown fee account err = %v, want ErrUnknownAccount", err)
	}
	if l.JournalLen() != 0 {
		t.Fatalf("rejected charges journaled %d transactions", l.JournalLen())
	}
}

// A plain posting that squats in the fee namespace blocks the fee
// charge under that key rather than being mistaken for it.
func TestPostWithFeeNamespaceCollision(t *testing.T) {
	l := feeLedger(t)
	if _, _, err := l.Post(FeeTxKey("pay-1"), "EUR",
		[]Entry{{"alice", -100}, {"bob", 100}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.PostWithFee(PostWithFeeRequest{
		IdempotencyKey: "pay-1", PayerID: "alice", PayeeID: "bob",
		FeeAccountID: "platform-fees", Principal: 10000, Rule: eurRule(),
	}); !errors.Is(err, ErrFeeKeyReused) {
		t.Fatalf("namespace collision err = %v, want ErrFeeKeyReused", err)
	}
}

// The payer's total debit respects active holds exactly like a
// direct posting: reserved funds cannot be spent on principal or
// fee.
func TestPostWithFeeRespectsHolds(t *testing.T) {
	l := feeLedger(t)
	if _, _, err := l.Post("fund-1", "EUR",
		[]Entry{{"bob", -10000}, {"alice", 10000}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.ReserveHold(ReserveHoldRequest{
		IdempotencyKey: "auth-1", AccountID: "alice", DestinationID: "bob", Amount: 9000,
	}); err != nil {
		t.Fatal(err)
	}
	// Principal 1000 + fee 55 = 1055; alice has 1000 available.
	if _, _, err := l.PostWithFee(PostWithFeeRequest{
		IdempotencyKey: "pay-1", PayerID: "alice", PayeeID: "bob",
		FeeAccountID: "platform-fees", Principal: 1000, Rule: eurRule(),
	}); !errors.Is(err, ErrInsufficientAvailable) {
		t.Fatalf("fee debit into held funds err = %v, want ErrInsufficientAvailable", err)
	}
	// A debit that fits in available balance still posts.
	charge(t, l, "pay-2", 900, eurRule()) // fee 53 (22.5 -> 23, +30), total 953
	if b, _ := l.Balance("alice"); b != 10000-953 {
		t.Fatalf("alice = %d, want %d", b, 10000-953)
	}
}

// A fee transaction is a three-account original, so Day 6 rules
// apply unchanged: partial reversal is refused, full reversal
// mirrors every entry — payer, payee and fee account all made
// whole, fee included.
func TestFeeTransactionFullReversalMirrorsFee(t *testing.T) {
	l := feeLedger(t)
	c := charge(t, l, "pay-1", 10000, eurRule())

	if _, _, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "refund-part", OriginalTransactionID: c.TransactionID, Amount: 1000,
	}); !errors.Is(err, ErrPartialReversalUnsupported) {
		t.Fatalf("partial reversal of fee tx err = %v, want ErrPartialReversalUnsupported", err)
	}
	view, dup, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "refund-all", OriginalTransactionID: c.TransactionID, Amount: 0,
		Reason: "order cancelled",
	})
	if err != nil || dup {
		t.Fatalf("full reversal: dup=%v err=%v", dup, err)
	}
	if view.Reversal.Amount != c.Total {
		t.Fatalf("reversed %d, want total %d (principal+fee)", view.Reversal.Amount, c.Total)
	}
	for _, account := range []string{"alice", "bob", "platform-fees"} {
		if b, _ := l.Balance(account); b != 0 {
			t.Fatalf("%s = %d after full reversal, want 0", account, b)
		}
	}
}

// Concurrent charges conserve money and charge each fee once:
// distinct keys all apply, the same key racing itself applies
// exactly once.
func TestConcurrentPostWithFeeConservesMoney(t *testing.T) {
	l := feeLedger(t)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := "pay-" + string(rune('a'+i%26)) + string(rune('0'+i/26))
			_, _, _ = l.PostWithFee(PostWithFeeRequest{
				IdempotencyKey: key, PayerID: "alice", PayeeID: "bob",
				FeeAccountID: "platform-fees", Principal: 10000, Rule: eurRule(),
			})
		}(i)
	}
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = l.PostWithFee(PostWithFeeRequest{
				IdempotencyKey: "same-key", PayerID: "alice", PayeeID: "bob",
				FeeAccountID: "platform-fees", Principal: 10000, Rule: eurRule(),
			})
		}()
	}
	wg.Wait()

	alice, _ := l.Balance("alice")
	bob, _ := l.Balance("bob")
	fees, _ := l.Balance("platform-fees")
	if alice+bob+fees != 0 {
		t.Fatalf("money not conserved: alice=%d bob=%d fees=%d", alice, bob, fees)
	}
	// 51 charges applied (50 distinct + 1 for the raced key).
	if bob != 51*10000 || fees != 51*280 || alice != -51*10280 {
		t.Fatalf("balances alice=%d bob=%d fees=%d, want 51 charges applied once each", alice, bob, fees)
	}
	if l.JournalLen() != 51 {
		t.Fatalf("journal = %d transactions, want 51", l.JournalLen())
	}
}
