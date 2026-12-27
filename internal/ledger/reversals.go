package ledger

// Refunds and reversals (Day 6): corrections as first-class reversing
// entries, never edits. The journal has been append-only since Day 1
// on the promise that a mistake is undone by a new balanced
// transaction pointing back at the original; this file is that
// promise kept.
//
// A reversal is itself an ordinary transaction (it appears in the
// journal, moves balances, emits transaction_posted in Postgres
// mode) plus a Reversal record linking it to the original
// transaction, the refunded amount and the client's reason. Partial
// refunds accumulate against the original: the sum of all reversals
// of one transaction can never exceed what that transaction
// originally moved, checked under the same mutex (journal mode) or
// row locks (Postgres) that serialise the money movement itself, so
// concurrent refunds cannot race past the cap.
//
// How much a transaction "moved" — its refundable amount — is the
// total net credit: entries are netted per account first, then the
// positive nets are summed (the negative nets sum to the same total,
// because the transaction balanced). Netting first matters for a
// transaction that touches one account on both sides: alice -100,
// bob +150, alice +50 moved 50 net, and refunding 200 (the gross
// credits) would invent money.
//
// Partial refunds are only defined for a simple transfer: exactly
// two accounts with non-zero nets, one payer and one payee (a hold
// capture qualifies; so does a transfer split over several entries
// between the same two accounts). The reversing entries are then
// the obvious scaled pair, payee -> payer. A multi-account
// original (a payout split across recipients, a payment plus a fee
// entry) can only be reversed in full, mirroring every original
// entry with its sign flipped. Proportionally scaling a split
// payout would need a rounding rule for the odd cent and a policy
// for which recipient absorbs it; refusing the partial and saying
// so beats inventing either. Callers who need to refund part of a
// split post that refund as its own transaction. See ADR 0005.
//
// A reversal cannot itself be reversed. Undoing a refund by
// "reversing the reversal" would make the cumulative cap
// meaningless (refund, un-refund, refund again...). To take back a
// mistaken refund, post a new payment; to refund more of the
// original, reverse the original further while any of it remains.
//
// Idempotency: the client key identifies one reversal. A retry with
// the same key and the same parameters (original, amount, reason)
// returns the original reversal with duplicate=true; the same key
// with different parameters is ErrReversalKeyReused, a conflict the
// caller must look at, because one of the two requests is not what
// the client thinks it sent. Amount 0 means "everything that
// remains", like capture's 0 means the full hold; that request is
// recorded as such, so a retry asking for "the remainder" still
// matches after the remainder has been refunded, while a retry
// naming a different explicit amount conflicts.
//
// The held-funds guard applies to reversals exactly as to direct
// postings: a refund debits the original payee, and it may not spend
// funds an active hold has reserved on that account. The payee's
// posted balance may still go negative when nothing is held (Day 1
// semantics: the ledger records obligations, it does not decide
// whether the merchant is good for them).

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

var (
	// ErrUnknownTransaction: no transaction with that ID here.
	ErrUnknownTransaction = errors.New("unknown transaction")
	// ErrUnknownReversal: no reversal with that ID here.
	ErrUnknownReversal = errors.New("unknown reversal")
	// ErrInvalidReversalAmount: refund amounts are positive minor
	// units, or 0 for "everything that remains".
	ErrInvalidReversalAmount = errors.New("reversal amount must be positive (or 0 for the full remaining amount)")
	// ErrRefundExceedsOriginal: this refund would take the
	// cumulative refunded total past what the original moved.
	ErrRefundExceedsOriginal = errors.New("refund exceeds the original transaction's remaining amount")
	// ErrPartialReversalUnsupported: the original is not a simple
	// two-account transfer, so only a full reversal is defined.
	ErrPartialReversalUnsupported = errors.New("partial reversal is only supported for simple two-account transfers; reverse in full or post the partial refund as its own transaction")
	// ErrCannotReverseReversal: a reversing transaction is not
	// itself reversible; reverse the original further, or post a
	// new payment to undo a mistaken refund.
	ErrCannotReverseReversal = errors.New("a reversal transaction cannot itself be reversed")
	// ErrReversalKeyReused: the idempotency key already identifies a
	// reversal with different parameters (or, defensively, a
	// transaction in the reversal key namespace).
	ErrReversalKeyReused = errors.New("reversal idempotency key already used with different parameters")
	// ErrInvalidReversalReason: reasons are short audit text.
	ErrInvalidReversalReason = errors.New("reversal reason is too long")
)

// MaxReversalReasonLen bounds the free-text reason. It is audit
// text a human reads in a dispute, not a document store; the
// Postgres schema enforces the same bound.
const MaxReversalReasonLen = 500

// Reversal links a reversing transaction back to the original it
// refunds. Amount is the resolved refund in minor units (never 0:
// a "full remaining" request is resolved before it is recorded).
// FullRemaining remembers that the client asked for the remainder
// rather than naming Amount, which is what an idempotent retry is
// matched against. Entries are the reversing transaction's balanced
// entries, in posted order.
type Reversal struct {
	ID                    string
	OriginalTransactionID string
	TransactionID         string // the reversing transaction
	Amount                int64  // minor units refunded by this reversal
	Currency              string
	Reason                string
	IdempotencyKey        string // client reversal key
	FullRemaining         bool
	Entries               []Entry
	CreatedAt             time.Time
}

// ReverseTransactionRequest is one refund. Amount == 0 refunds
// everything that remains of the original; a positive Amount is a
// partial refund and must fit in what remains. Reason is optional
// audit text ("customer returned the item"), stored and broadcast
// to outbox consumers in Postgres mode — never put secrets in it.
type ReverseTransactionRequest struct {
	IdempotencyKey        string
	OriginalTransactionID string
	Amount                int64 // minor units; 0 = full remaining
	Reason                string
}

// ReversalView is a reversal plus the original's refund position as
// it stands now: what the original moved, what has been refunded
// in total (this reversal included), and what can still be
// refunded. The totals are read-time facts, not stored on the
// reversal, so a later partial refund is reflected here too.
type ReversalView struct {
	Reversal            Reversal
	OriginalAmount      int64
	RefundedAmount      int64
	RemainingRefundable int64
}

// TransactionView is one transaction plus its refund position.
// Reversal is set when this transaction is itself a reversing
// transaction; Reversals lists the refunds issued against it (in
// issue order). A transaction is never both: reversals cannot be
// reversed, so a reversing transaction has no Reversals.
type TransactionView struct {
	Transaction         Transaction
	OriginalAmount      int64
	RefundedAmount      int64
	RemainingRefundable int64
	Reversal            *Reversal
	Reversals           []Reversal
}

// ReversalTxKey namespaces a reversing transaction's idempotency
// key by the client's reversal key, so it can never collide with a
// client posting key in the shared byKey map / transactions table.
// The client's key itself lives on the Reversal.
func ReversalTxKey(clientKey string) string { return "reversal:" + clientKey }

// RefundableAmount is what a transaction moved: the sum of the
// positive per-account nets of its entries (see the file comment
// for why netting comes first). It is also the cumulative cap on
// refunds of that transaction.
func RefundableAmount(entries []Entry) int64 {
	net := map[string]int64{}
	for _, e := range entries {
		net[e.Account] += e.Amount
	}
	var total int64
	for _, amount := range net {
		if amount > 0 {
			total += amount
		}
	}
	return total
}

// ReversalEntriesFor computes the balanced reversing entries for
// refunding amount minor units of an original whose entries are
// given and of which refundedBefore has already been refunded. It
// returns the entries and the original's refundable amount.
//
// The rules (ADR 0005): amount must be positive and fit in what
// remains; a first, full reversal mirrors every original entry
// negated, whatever shape the original had; anything else requires
// a simple two-account transfer and produces the scaled pair.
// Both stores call this, so journal and Postgres can never disagree
// about what a refund's entries are.
func ReversalEntriesFor(original []Entry, amount, refundedBefore int64) ([]Entry, int64, error) {
	originalAmount := RefundableAmount(original)
	if amount <= 0 {
		return nil, originalAmount, ErrInvalidReversalAmount
	}
	if refundedBefore < 0 || refundedBefore > originalAmount {
		return nil, originalAmount, fmt.Errorf(
			"%w: %d already refunded of %d", ErrRefundExceedsOriginal, refundedBefore, originalAmount)
	}
	if remaining := originalAmount - refundedBefore; amount > remaining {
		return nil, originalAmount, fmt.Errorf(
			"%w: %d remains of %d, refund asked %d",
			ErrRefundExceedsOriginal, remaining, originalAmount, amount)
	}
	if refundedBefore == 0 && amount == originalAmount {
		// Full reversal of an untouched original: mirror every
		// entry exactly, preserving the original's shape and order,
		// so statements read as the original read backwards.
		entries := make([]Entry, len(original))
		for i, e := range original {
			entries[i] = Entry{Account: e.Account, Amount: -e.Amount}
		}
		return entries, originalAmount, nil
	}
	// Partial (or final-remainder) refund: only a simple transfer
	// has an unambiguous scaled pair.
	payer, payee, ok := simpleTransfer(original)
	if !ok {
		return nil, originalAmount, ErrPartialReversalUnsupported
	}
	return []Entry{
		{Account: payee, Amount: -amount},
		{Account: payer, Amount: amount},
	}, originalAmount, nil
}

// simpleTransfer reports whether entries net to exactly one payer
// (negative net) and one payee (positive net), and names them.
// Accounts whose entries net to zero do not disqualify the
// transfer: they neither paid nor received, net.
func simpleTransfer(entries []Entry) (payer, payee string, ok bool) {
	net := map[string]int64{}
	for _, e := range entries {
		net[e.Account] += e.Amount
	}
	for account, amount := range net {
		switch {
		case amount < 0:
			if payer != "" {
				return "", "", false
			}
			payer = account
		case amount > 0:
			if payee != "" {
				return "", "", false
			}
			payee = account
		}
	}
	return payer, payee, payer != "" && payee != ""
}

// ValidateReversalRequest checks a refund request's shape without
// any store state: key present, original named, amount not
// negative, reason within bounds. Whether the amount fits what
// remains needs the original, so that check lives with the stores.
// Shared by both stores so their validation cannot drift.
func ValidateReversalRequest(req ReverseTransactionRequest) error {
	if req.IdempotencyKey == "" {
		return ErrEmptyIdempotencyKey
	}
	if req.OriginalTransactionID == "" {
		return ErrUnknownTransaction
	}
	if req.Amount < 0 {
		return ErrInvalidReversalAmount
	}
	if utf8.RuneCountInString(req.Reason) > MaxReversalReasonLen {
		return fmt.Errorf("%w: %d characters, max %d",
			ErrInvalidReversalReason, utf8.RuneCountInString(req.Reason), MaxReversalReasonLen)
	}
	return nil
}

// SameReversalRequest reports whether req is the same refund as the
// recorded reversal r — the idempotent-retry test. A
// full-remaining request matches only a full-remaining reversal
// (the remainder it named has since been refunded, possibly by
// this very reversal); an explicit amount matches only the same
// explicit amount. Original and reason must match exactly.
func SameReversalRequest(r Reversal, req ReverseTransactionRequest) bool {
	if r.OriginalTransactionID != req.OriginalTransactionID || r.Reason != req.Reason {
		return false
	}
	if req.Amount == 0 {
		return r.FullRemaining
	}
	return !r.FullRemaining && r.Amount == req.Amount
}

// ReverseTransaction refunds all or part of a posted transaction as
// a new reversing transaction linked to the original. Amount 0
// refunds everything that remains. A retry with the same key and
// parameters returns the original reversal with duplicate=true; the
// same key with different parameters is ErrReversalKeyReused.
func (l *Ledger) ReverseTransaction(req ReverseTransactionRequest) (ReversalView, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := ValidateReversalRequest(req); err != nil {
		return ReversalView{}, false, err
	}
	if id, ok := l.reversalByKey[req.IdempotencyKey]; ok {
		r := l.reversals[id]
		if !SameReversalRequest(*r, req) {
			return ReversalView{}, false, fmt.Errorf("%w: %s", ErrReversalKeyReused, r.ID)
		}
		return l.reversalViewLocked(r), true, nil
	}
	// A posting that squatted in the reversal namespace (a client
	// literally posting with key "reversal:<this key>") must not be
	// mistaken for this refund, and the refund cannot proceed under
	// a key whose transaction slot is taken.
	if _, taken := l.byKey[ReversalTxKey(req.IdempotencyKey)]; taken {
		return ReversalView{}, false, fmt.Errorf("%w: key namespace collision", ErrReversalKeyReused)
	}
	original, ok := l.transactionLocked(req.OriginalTransactionID)
	if !ok {
		return ReversalView{}, false, fmt.Errorf("%w: %s", ErrUnknownTransaction, req.OriginalTransactionID)
	}
	if _, isReversal := l.reversalByTx[original.ID]; isReversal {
		return ReversalView{}, false, fmt.Errorf("%w: %s", ErrCannotReverseReversal, original.ID)
	}
	refundedBefore := l.refundedByOriginal[original.ID]
	amount := req.Amount
	if amount == 0 {
		amount = RefundableAmount(original.Entries) - refundedBefore
		if amount <= 0 {
			return ReversalView{}, false, fmt.Errorf(
				"%w: %s is already fully refunded", ErrRefundExceedsOriginal, original.ID)
		}
	}
	entries, _, err := ReversalEntriesFor(original.Entries, amount, refundedBefore)
	if err != nil {
		return ReversalView{}, false, err
	}
	now := l.now()
	// Held-funds guard, same rule as Post: the refund debits the
	// original payee(s); it may not spend reserved funds. Due holds
	// on touched accounts expire first so they stop reserving.
	touched := map[string]bool{}
	for _, e := range entries {
		touched[e.Account] = true
	}
	if err := l.expireDueLocked(now, touched); err != nil {
		return ReversalView{}, false, err
	}
	net := map[string]int64{}
	for _, e := range entries {
		net[e.Account] += e.Amount
	}
	for account, delta := range net {
		if held := l.heldLocked(account); delta < 0 && held > 0 && l.balances[account]+delta < held {
			return ReversalView{}, false, fmt.Errorf(
				"%w: reversal would spend funds reserved by active holds on %s",
				ErrInsufficientAvailable, account)
		}
	}
	r := &Reversal{
		ID:                    fmt.Sprintf("rev_%06d", l.reversalSeq+1),
		OriginalTransactionID: original.ID,
		TransactionID:         fmt.Sprintf("tx_%06d", l.seq+1),
		Amount:                amount,
		Currency:              original.Currency,
		Reason:                req.Reason,
		IdempotencyKey:        req.IdempotencyKey,
		FullRemaining:         req.Amount == 0,
		Entries:               entries,
		CreatedAt:             now,
	}
	// One journal record for link + money movement + cap accounting:
	// recovery either sees the whole refund or none of it.
	if l.wal != nil {
		rec := store.Record{
			Type:           store.RecordTransactionReversed,
			ReversalID:     r.ID,
			OriginalTxID:   r.OriginalTransactionID,
			TxID:           r.TransactionID,
			IdempotencyKey: r.IdempotencyKey,
			Currency:       r.Currency,
			Amount:         r.Amount,
			Reason:         r.Reason,
			FullRemaining:  r.FullRemaining,
			Entries:        make([]store.Entry, len(entries)),
			Timestamp:      now,
		}
		for i, e := range entries {
			rec.Entries[i] = store.Entry{Account: e.Account, Amount: e.Amount}
		}
		if err := l.wal.Append(rec); err != nil {
			return ReversalView{}, false, fmt.Errorf("journal transaction_reversed: %w", err)
		}
	}
	l.applyReversalLocked(r)
	return l.reversalViewLocked(r), false, nil
}

// applyReversalLocked folds a validated reversal into memory: the
// reversing transaction joins the journal, balances move, the link
// and the cumulative refunded total are recorded. Caller holds mu
// (or is recovery, before the ledger is shared) and has already
// journaled the record when a WAL is attached.
func (l *Ledger) applyReversalLocked(r *Reversal) {
	for _, e := range r.Entries {
		l.balances[e.Account] += e.Amount
	}
	l.journal = append(l.journal, Transaction{
		ID:             r.TransactionID,
		IdempotencyKey: ReversalTxKey(r.IdempotencyKey),
		Currency:       r.Currency,
		Entries:        append([]Entry(nil), r.Entries...),
		CreatedAt:      r.CreatedAt,
	})
	l.byKey[ReversalTxKey(r.IdempotencyKey)] = r.TransactionID
	l.reversals[r.ID] = r
	l.reversalByKey[r.IdempotencyKey] = r.ID
	l.reversalByTx[r.TransactionID] = r.ID
	l.refundedByOriginal[r.OriginalTransactionID] += r.Amount
	if seq, err := parseTxSeq(r.TransactionID); err == nil && seq > l.seq {
		l.seq = seq
	}
	if seq, err := parseReversalSeq(r.ID); err == nil && seq > l.reversalSeq {
		l.reversalSeq = seq
	}
}

// GetReversal returns one reversal with the original's current
// refund position.
func (l *Ledger) GetReversal(reversalID string) (ReversalView, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.reversals[reversalID]
	if !ok {
		return ReversalView{}, fmt.Errorf("%w: %s", ErrUnknownReversal, reversalID)
	}
	return l.reversalViewLocked(r), nil
}

// GetTransaction returns one transaction with its refund position
// and, where relevant, its reversal link or the refunds against it.
func (l *Ledger) GetTransaction(txID string) (TransactionView, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	tx, ok := l.transactionLocked(txID)
	if !ok {
		return TransactionView{}, fmt.Errorf("%w: %s", ErrUnknownTransaction, txID)
	}
	return l.transactionViewLocked(tx), nil
}

func (l *Ledger) reversalViewLocked(r *Reversal) ReversalView {
	original, _ := l.transactionLocked(r.OriginalTransactionID)
	originalAmount := RefundableAmount(original.Entries)
	refunded := l.refundedByOriginal[r.OriginalTransactionID]
	return ReversalView{
		Reversal:            *r,
		OriginalAmount:      originalAmount,
		RefundedAmount:      refunded,
		RemainingRefundable: originalAmount - refunded,
	}
}

func (l *Ledger) transactionViewLocked(tx Transaction) TransactionView {
	originalAmount := RefundableAmount(tx.Entries)
	refunded := l.refundedByOriginal[tx.ID]
	view := TransactionView{
		Transaction:         tx,
		OriginalAmount:      originalAmount,
		RefundedAmount:      refunded,
		RemainingRefundable: originalAmount - refunded,
	}
	if id, ok := l.reversalByTx[tx.ID]; ok {
		r := *l.reversals[id]
		view.Reversal = &r
	}
	for _, candidate := range l.journal {
		if id, ok := l.reversalByTx[candidate.ID]; ok {
			if r := l.reversals[id]; r.OriginalTransactionID == tx.ID {
				view.Reversals = append(view.Reversals, *r)
			}
		}
	}
	return view
}

// transactionLocked finds a posted transaction by ID. The journal
// slice is the index: reversal is not a hot path, and a second
// index map would be one more structure every posting path (post,
// capture, recovery, import) must keep in sync.
func (l *Ledger) transactionLocked(txID string) (Transaction, bool) {
	for _, tx := range l.journal {
		if tx.ID == txID {
			return tx, true
		}
	}
	return Transaction{}, false
}

// applyRecoveredReversal folds one transaction_reversed record back
// into memory during recovery, re-checking every invariant the live
// path checked: the original exists earlier in the journal and is
// not itself a reversal, the key and IDs are fresh, the amount fits
// what remained at that point, and the entries are exactly the
// reversing entries the rules produce. The held-funds guard is not
// re-checked, matching transaction_posted recovery: the guard ran
// live, in journal order, and replaying history must reproduce it,
// not re-litigate it against hold states that materialised later.
func (l *Ledger) applyRecoveredReversal(rec store.Record) error {
	if rec.ReversalID == "" || rec.IdempotencyKey == "" {
		return errors.New("transaction_reversed record missing reversal id or idempotency key")
	}
	if _, dup := l.reversals[rec.ReversalID]; dup {
		return fmt.Errorf("duplicate reversal %q in journal", rec.ReversalID)
	}
	if _, dup := l.reversalByKey[rec.IdempotencyKey]; dup {
		return fmt.Errorf("duplicate reversal idempotency key %q in journal", rec.IdempotencyKey)
	}
	if _, dup := l.byKey[ReversalTxKey(rec.IdempotencyKey)]; dup {
		return fmt.Errorf("reversal key %q collides with a transaction in journal", rec.IdempotencyKey)
	}
	original, ok := l.transactionLocked(rec.OriginalTxID)
	if !ok {
		return fmt.Errorf("%w: %s in journal", ErrUnknownTransaction, rec.OriginalTxID)
	}
	if _, isReversal := l.reversalByTx[original.ID]; isReversal {
		return fmt.Errorf("%w: %s in journal", ErrCannotReverseReversal, original.ID)
	}
	if rec.Currency != original.Currency {
		return fmt.Errorf("%w: reversal %s is %s, original is %s",
			ErrCurrencyMismatch, rec.ReversalID, rec.Currency, original.Currency)
	}
	if err := ValidateReversalRequest(ReverseTransactionRequest{
		IdempotencyKey: rec.IdempotencyKey, OriginalTransactionID: rec.OriginalTxID,
		Amount: rec.Amount, Reason: rec.Reason,
	}); err != nil {
		return err
	}
	if rec.Amount <= 0 {
		return ErrInvalidReversalAmount
	}
	expected, originalAmount, err := ReversalEntriesFor(
		original.Entries, rec.Amount, l.refundedByOriginal[original.ID])
	if err != nil {
		return err
	}
	if rec.FullRemaining && rec.Amount != originalAmount-l.refundedByOriginal[original.ID] {
		return fmt.Errorf("transaction_reversed record for %s claims full remaining but refunds %d of %d remaining",
			rec.ReversalID, rec.Amount, originalAmount-l.refundedByOriginal[original.ID])
	}
	if len(rec.Entries) != len(expected) {
		return fmt.Errorf("transaction_reversed record for %s does not match the reversing entries", rec.ReversalID)
	}
	for i, e := range expected {
		if rec.Entries[i].Account != e.Account || rec.Entries[i].Amount != e.Amount {
			return fmt.Errorf("transaction_reversed record for %s does not match the reversing entries", rec.ReversalID)
		}
	}
	if _, err := parseTxSeq(rec.TxID); err != nil {
		return err
	}
	if _, err := parseReversalSeq(rec.ReversalID); err != nil {
		return err
	}
	l.applyReversalLocked(&Reversal{
		ID:                    rec.ReversalID,
		OriginalTransactionID: rec.OriginalTxID,
		TransactionID:         rec.TxID,
		Amount:                rec.Amount,
		Currency:              rec.Currency,
		Reason:                rec.Reason,
		IdempotencyKey:        rec.IdempotencyKey,
		FullRemaining:         rec.FullRemaining,
		Entries:               expected,
		CreatedAt:             rec.Timestamp,
	})
	return nil
}

func parseReversalSeq(reversalID string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(reversalID, "rev_"))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("malformed reversal id %q in journal", reversalID)
	}
	return n, nil
}
