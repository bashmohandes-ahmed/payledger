package ledger

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// paid returns a funded ledger (alice 10000) plus a 4000 payment
// alice -> bob, the transaction most refund tests reverse.
func paid(t *testing.T) (*Ledger, string) {
	t.Helper()
	l := funded(t)
	txID, dup, err := l.Post("pay-1", "EUR", []Entry{{"alice", -4000}, {"bob", 4000}})
	if err != nil || dup {
		t.Fatalf("pay: tx=%s dup=%v err=%v", txID, dup, err)
	}
	return l, txID
}

func refund(t *testing.T, l *Ledger, key, txID string, amount int64) ReversalView {
	t.Helper()
	view, dup, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: key, OriginalTransactionID: txID, Amount: amount,
	})
	if err != nil || dup {
		t.Fatalf("ReverseTransaction(%s, %d): dup=%v err=%v", key, amount, dup, err)
	}
	return view
}

func TestFullReversalMirrorsOriginal(t *testing.T) {
	l, txID := paid(t)
	view := refund(t, l, "refund-1", txID, 0) // 0 = everything that remains
	r := view.Reversal
	if r.OriginalTransactionID != txID || r.Amount != 4000 || !r.FullRemaining {
		t.Fatalf("reversal = %+v", r)
	}
	if len(r.Entries) != 2 || r.Entries[0] != (Entry{"alice", 4000}) || r.Entries[1] != (Entry{"bob", -4000}) {
		t.Fatalf("reversing entries = %+v, want the original mirrored", r.Entries)
	}
	if view.OriginalAmount != 4000 || view.RefundedAmount != 4000 || view.RemainingRefundable != 0 {
		t.Fatalf("view totals = %+v", view)
	}
	if b, _ := l.Balance("alice"); b != 10000 {
		t.Fatalf("alice = %d, want 10000 (made whole)", b)
	}
	if b, _ := l.Balance("bob"); b != 0 {
		t.Fatalf("bob = %d, want 0", b)
	}
	// The reversing transaction is a real journal transaction, and
	// reading it back names what it reverses.
	txView, err := l.GetTransaction(r.TransactionID)
	if err != nil || txView.Reversal == nil || txView.Reversal.ID != r.ID {
		t.Fatalf("reversing tx view = %+v, %v", txView, err)
	}
	origView, err := l.GetTransaction(txID)
	if err != nil || len(origView.Reversals) != 1 || origView.Reversals[0].ID != r.ID ||
		origView.RemainingRefundable != 0 {
		t.Fatalf("original view = %+v, %v", origView, err)
	}
}

func TestPartialRefundsAccumulateToCap(t *testing.T) {
	l, txID := paid(t)
	v1 := refund(t, l, "refund-1", txID, 1000)
	if v1.RefundedAmount != 1000 || v1.RemainingRefundable != 3000 {
		t.Fatalf("after first partial: %+v", v1)
	}
	if v1.Reversal.Entries[0] != (Entry{"bob", -1000}) || v1.Reversal.Entries[1] != (Entry{"alice", 1000}) {
		t.Fatalf("partial entries = %+v, want scaled payee -> payer", v1.Reversal.Entries)
	}
	v2 := refund(t, l, "refund-2", txID, 1500)
	if v2.RefundedAmount != 2500 || v2.RemainingRefundable != 1500 {
		t.Fatalf("after second partial: %+v", v2)
	}
	// Amount 0 now means the 1500 that remains, not the original 4000.
	v3 := refund(t, l, "refund-3", txID, 0)
	if v3.Reversal.Amount != 1500 || v3.RemainingRefundable != 0 {
		t.Fatalf("final remainder: %+v", v3)
	}
	if b, _ := l.Balance("alice"); b != 10000 {
		t.Fatalf("alice = %d, want 10000", b)
	}
	if view, _ := l.GetTransaction(txID); len(view.Reversals) != 3 {
		t.Fatalf("original lists %d reversals, want 3", len(view.Reversals))
	}
	// An earlier reversal read back later shows today's totals.
	if got, _ := l.GetReversal(v1.Reversal.ID); got.RefundedAmount != 4000 || got.RemainingRefundable != 0 {
		t.Fatalf("first reversal view now = %+v", got)
	}
}

func TestOverRefundRejected(t *testing.T) {
	l, txID := paid(t)
	if _, _, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "r1", OriginalTransactionID: txID, Amount: 4001,
	}); !errors.Is(err, ErrRefundExceedsOriginal) {
		t.Fatalf("refund past original err = %v", err)
	}
	refund(t, l, "r2", txID, 3000)
	// Cumulative: 3000 already refunded, so 1001 more exceeds the
	// original even though it is under 4000 on its own.
	if _, _, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "r3", OriginalTransactionID: txID, Amount: 1001,
	}); !errors.Is(err, ErrRefundExceedsOriginal) {
		t.Fatalf("cumulative over-refund err = %v", err)
	}
	refund(t, l, "r4", txID, 1000)
	// Fully refunded: any further refund, explicit or "the
	// remainder", exceeds what remains (nothing).
	for _, amount := range []int64{1, 0} {
		if _, _, err := l.ReverseTransaction(ReverseTransactionRequest{
			IdempotencyKey: fmt.Sprintf("r5-%d", amount), OriginalTransactionID: txID, Amount: amount,
		}); !errors.Is(err, ErrRefundExceedsOriginal) {
			t.Fatalf("refund after full (amount %d) err = %v", amount, err)
		}
	}
	if b, _ := l.Balance("bob"); b != 0 {
		t.Fatalf("bob = %d, want 0 (rejected refunds moved nothing)", b)
	}
}

func TestReversalIdempotentRetryAndKeyConflict(t *testing.T) {
	l, txID := paid(t)
	first := refund(t, l, "refund-1", txID, 1000)
	again, dup, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "refund-1", OriginalTransactionID: txID, Amount: 1000,
	})
	if err != nil || !dup || again.Reversal.ID != first.Reversal.ID {
		t.Fatalf("retry = %+v dup=%v err=%v", again, dup, err)
	}
	if b, _ := l.Balance("alice"); b != 7000 {
		t.Fatalf("alice = %d, want 7000 (refunded once)", b)
	}
	// Same key, different parameters: a conflict, whichever field
	// differs — one of the two requests is not what the client
	// thinks it sent.
	otherTx, _, err := l.Post("pay-2", "EUR", []Entry{{"alice", -500}, {"bob", 500}})
	if err != nil {
		t.Fatal(err)
	}
	conflicts := []ReverseTransactionRequest{
		{IdempotencyKey: "refund-1", OriginalTransactionID: txID, Amount: 999},
		{IdempotencyKey: "refund-1", OriginalTransactionID: txID, Amount: 0},
		{IdempotencyKey: "refund-1", OriginalTransactionID: txID, Amount: 1000, Reason: "changed"},
		{IdempotencyKey: "refund-1", OriginalTransactionID: otherTx, Amount: 1000},
	}
	for i, req := range conflicts {
		if _, _, err := l.ReverseTransaction(req); !errors.Is(err, ErrReversalKeyReused) {
			t.Errorf("conflict %d err = %v, want ErrReversalKeyReused", i, err)
		}
	}
	// A full-remaining request retries as itself even after the
	// remainder is gone, but naming that amount explicitly under
	// the same key is a different request.
	full := refund(t, l, "refund-full", txID, 0)
	if full.Reversal.Amount != 3000 {
		t.Fatalf("full remaining amount = %d, want 3000", full.Reversal.Amount)
	}
	if again, dup, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "refund-full", OriginalTransactionID: txID, Amount: 0,
	}); err != nil || !dup || again.Reversal.ID != full.Reversal.ID {
		t.Fatalf("full-remaining retry = %+v dup=%v err=%v", again, dup, err)
	}
	if _, _, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "refund-full", OriginalTransactionID: txID, Amount: 3000,
	}); !errors.Is(err, ErrReversalKeyReused) {
		t.Fatalf("explicit amount under full-remaining key err = %v", err)
	}
}

func TestReverseOfReversalAndUnknown(t *testing.T) {
	l, txID := paid(t)
	view := refund(t, l, "refund-1", txID, 1000)
	if _, _, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "undo", OriginalTransactionID: view.Reversal.TransactionID, Amount: 1000,
	}); !errors.Is(err, ErrCannotReverseReversal) {
		t.Fatalf("reverse-of-reversal err = %v", err)
	}
	if _, _, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "ghost", OriginalTransactionID: "tx_999999", Amount: 1,
	}); !errors.Is(err, ErrUnknownTransaction) {
		t.Fatalf("unknown original err = %v", err)
	}
	if _, err := l.GetTransaction("tx_999999"); !errors.Is(err, ErrUnknownTransaction) {
		t.Fatalf("get unknown transaction err = %v", err)
	}
	if _, err := l.GetReversal("rev_999999"); !errors.Is(err, ErrUnknownReversal) {
		t.Fatalf("get unknown reversal err = %v", err)
	}
	// The way back from a mistaken refund is a new payment, and
	// refunding more of the original still works.
	refund(t, l, "refund-2", txID, 500)
}

// A split payout (one payer, two recipients) reverses in full by
// mirroring every entry; a partial has no unambiguous scaled form
// and is refused rather than rounded into existence.
func TestMultiEntryOriginalReversesInFullOnly(t *testing.T) {
	l := funded(t)
	if err := l.OpenAccount("carol", "EUR"); err != nil {
		t.Fatal(err)
	}
	txID, _, err := l.Post("payout-1", "EUR", []Entry{
		{"alice", -10000}, {"bob", 6000}, {"carol", 4000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "r1", OriginalTransactionID: txID, Amount: 5000,
	}); !errors.Is(err, ErrPartialReversalUnsupported) {
		t.Fatalf("partial split payout err = %v", err)
	}
	view := refund(t, l, "r2", txID, 0)
	want := []Entry{{"alice", 10000}, {"bob", -6000}, {"carol", -4000}}
	if len(view.Reversal.Entries) != len(want) {
		t.Fatalf("entries = %+v", view.Reversal.Entries)
	}
	for i, e := range want {
		if view.Reversal.Entries[i] != e {
			t.Fatalf("entry %d = %+v, want %+v (exact mirror)", i, view.Reversal.Entries[i], e)
		}
	}
	for account, balance := range map[string]int64{"alice": 10000, "bob": 0, "carol": 0} {
		if b, _ := l.Balance(account); b != balance {
			t.Errorf("%s = %d, want %d", account, b, balance)
		}
	}
	// Naming the full amount explicitly is also a full reversal.
	l2 := funded(t)
	_ = l2.OpenAccount("fees", "EUR")
	feeTx, _, err := l2.Post("pay-fee", "EUR", []Entry{
		{"alice", -4000}, {"bob", 3880}, {"fees", 120},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := l2.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "r1", OriginalTransactionID: feeTx, Amount: 2000,
	}); !errors.Is(err, ErrPartialReversalUnsupported) {
		t.Fatalf("partial payment-with-fee err = %v", err)
	}
	view = refund(t, l2, "r2", feeTx, 4000)
	if view.RemainingRefundable != 0 || len(view.Reversal.Entries) != 3 {
		t.Fatalf("explicit full reversal = %+v", view)
	}
}

// Entries split across the same two accounts still net to a simple
// transfer, so partial refunds scale the net pair.
func TestAggregatedSimpleTransferPartial(t *testing.T) {
	l := funded(t)
	txID, _, err := l.Post("pay-split", "EUR", []Entry{
		{"alice", -2500}, {"alice", -1500}, {"bob", 4000},
	})
	if err != nil {
		t.Fatal(err)
	}
	view := refund(t, l, "r1", txID, 1000)
	if view.OriginalAmount != 4000 || len(view.Reversal.Entries) != 2 ||
		view.Reversal.Entries[0] != (Entry{"bob", -1000}) {
		t.Fatalf("aggregated partial = %+v", view)
	}
}

// The refundable amount nets per account first: a transaction that
// touches one account on both sides moved only its net.
func TestRefundableAmountNetsPerAccount(t *testing.T) {
	entries := []Entry{{"alice", -200}, {"bob", 150}, {"alice", 50}}
	if got := RefundableAmount(entries); got != 150 {
		t.Fatalf("RefundableAmount = %d, want 150 (net), not 200 (gross credits)", got)
	}
	reversing, original, err := ReversalEntriesFor(entries, 20, 0)
	if err != nil || original != 150 {
		t.Fatalf("partial of netted transfer: original=%d err=%v", original, err)
	}
	if len(reversing) != 2 || reversing[0] != (Entry{"bob", -20}) || reversing[1] != (Entry{"alice", 20}) {
		t.Fatalf("reversing = %+v", reversing)
	}
	if _, _, err := ReversalEntriesFor(entries, 151, 0); !errors.Is(err, ErrRefundExceedsOriginal) {
		t.Fatalf("refund past net err = %v", err)
	}
}

// A hold capture is an ordinary transaction and refunds like one;
// the hold itself stays captured (the refund is separate money
// movement, not an un-capture).
func TestCaptureTransactionCanBeRefunded(t *testing.T) {
	l := funded(t)
	h := reserve(t, l, "auth-1", 4000)
	captured, captureTx, _, err := l.CaptureHold(h.ID, "cap-1", 2500)
	if err != nil {
		t.Fatal(err)
	}
	view := refund(t, l, "refund-1", captureTx, 1000)
	if view.OriginalAmount != 2500 || view.RemainingRefundable != 1500 {
		t.Fatalf("capture refund = %+v", view)
	}
	if b, _ := l.Balance("alice"); b != 8500 { // 10000 - 2500 + 1000
		t.Fatalf("alice = %d, want 8500", b)
	}
	if b, _ := l.Balance("bob"); b != 1500 {
		t.Fatalf("bob = %d, want 1500", b)
	}
	if got, _ := l.GetHold(captured.ID); got.State != HoldCaptured {
		t.Fatalf("hold after refund = %s, want still captured", got.State)
	}
}

// A refund debits the original payee, so the held-funds guard
// applies: it cannot spend what an active hold reserved.
func TestReversalRespectsHeldFunds(t *testing.T) {
	l, txID := paid(t) // bob has 4000
	if _, _, err := l.ReserveHold(ReserveHoldRequest{
		IdempotencyKey: "auth-bob", AccountID: "bob", DestinationID: "alice", Amount: 3000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "r1", OriginalTransactionID: txID, Amount: 2000,
	}); !errors.Is(err, ErrInsufficientAvailable) {
		t.Fatalf("refund into held funds err = %v", err)
	}
	// Refunding down to exactly the held total is fine.
	refund(t, l, "r2", txID, 1000)
	if b, _ := l.Balances("bob"); b.Posted != 3000 || b.Held != 3000 || b.Available != 0 {
		t.Fatalf("bob after refund = %+v", b)
	}
}

func TestReversalValidation(t *testing.T) {
	l, txID := paid(t)
	cases := []struct {
		name string
		req  ReverseTransactionRequest
		want error
	}{
		{"no key", ReverseTransactionRequest{OriginalTransactionID: txID, Amount: 1}, ErrEmptyIdempotencyKey},
		{"no original", ReverseTransactionRequest{IdempotencyKey: "k", Amount: 1}, ErrUnknownTransaction},
		{"negative", ReverseTransactionRequest{IdempotencyKey: "k", OriginalTransactionID: txID, Amount: -5}, ErrInvalidReversalAmount},
		{"reason too long", ReverseTransactionRequest{
			IdempotencyKey: "k", OriginalTransactionID: txID, Amount: 1,
			Reason: strings.Repeat("x", MaxReversalReasonLen+1),
		}, ErrInvalidReversalReason},
	}
	for _, tc := range cases {
		if _, _, err := l.ReverseTransaction(tc.req); !errors.Is(err, tc.want) {
			t.Errorf("%s err = %v, want %v", tc.name, err, tc.want)
		}
	}
	// A reason at exactly the bound is accepted and stored.
	view, _, err := l.ReverseTransaction(ReverseTransactionRequest{
		IdempotencyKey: "ok", OriginalTransactionID: txID, Amount: 1,
		Reason: strings.Repeat("x", MaxReversalReasonLen),
	})
	if err != nil || len(view.Reversal.Reason) != MaxReversalReasonLen {
		t.Fatalf("max-length reason: err=%v", err)
	}
}

// 50 concurrent refunds of 300 against a 10000 payment: exactly 33
// fit (9900), the rest are refused, and the cumulative total never
// passes the original.
func TestConcurrentRefundsNeverExceedOriginal(t *testing.T) {
	l := funded(t)
	txID, _, err := l.Post("pay-big", "EUR", []Entry{{"alice", -10000}, {"bob", 10000}})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 50)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := l.ReverseTransaction(ReverseTransactionRequest{
				IdempotencyKey:        fmt.Sprintf("refund-%d", i),
				OriginalTransactionID: txID, Amount: 300,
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
		case errors.Is(err, ErrRefundExceedsOriginal):
			refused++
		default:
			t.Fatalf("unexpected refund error: %v", err)
		}
	}
	if ok != 33 || refused != 17 {
		t.Fatalf("refunded %d, refused %d; want 33/17", ok, refused)
	}
	if view, _ := l.GetTransaction(txID); view.RefundedAmount != 9900 || view.RemainingRefundable != 100 {
		t.Fatalf("original after concurrent refunds = %+v", view)
	}
	if b, _ := l.Balance("bob"); b != 100 {
		t.Fatalf("bob = %d, want 100", b)
	}
}
