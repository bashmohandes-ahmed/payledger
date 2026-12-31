package ledger

// Fees (Day 9): configurable fee rules applied as explicit entries,
// never hidden adjustments.
//
// The model is "payer on top": the payer is debited principal+fee,
// the payee is credited the full principal, and the fee account is
// credited the fee, as three visible entries in one balanced
// transaction:
//
//	payer        -(principal + fee)
//	payee        +principal
//	fee account  +fee
//
// The alternative — splitting the fee out of the amount, so the
// payee receives principal-fee — makes the amount the payee was
// quoted depend on a rule they may not control, and turns every
// statement into an argument about which number was "the payment".
// On-top keeps the principal exact and the fee separately auditable:
// anyone reading the journal can see what the payment was and what
// the platform charged for it, as different lines. A caller who
// wants split-from-amount semantics can post that shape directly
// with Post; this file does not hide it inside a flag.
//
// A fee rule is a percentage in basis points (1 bp = 0.01%) and/or a
// fixed amount in minor units, optionally clamped between a minimum
// and a maximum. The percentage part is computed in integer
// arithmetic only — floats never touch money, here as everywhere in
// this ledger — with an explicit rounding mode, because
// principal*bps/10000 rarely lands on a whole minor unit and the
// odd cent has to go somewhere by a stated rule, not by accident.
// The fixed part is exact. Clamps apply last, to the summed fee.
//
// Zero fee is a real case (a promotional rule, a percentage of a
// tiny principal rounding to nothing): the transaction then has
// exactly the two principal entries and no fee entry at all. A
// zero-amount entry would be rejected by the ledger's own rules
// (ErrZeroAmount) and would be noise on a statement; the FeeCharge
// record still shows Fee == 0, so "no fee was charged" is a stated
// fact, not an absence someone has to infer.
//
// The three accounts must be distinct. A fee account equal to the
// payer would net the fee away inside one account's balance — the
// exact hidden adjustment this design exists to prevent — and a fee
// account equal to the payee would blur platform revenue into
// merchant receipts. Both are rejected, including for a zero fee,
// so a misconfigured rule fails on the first transaction instead of
// the first non-zero one. The fee account must exist and be in the
// rule's currency, again even when the computed fee is zero.
//
// Idempotency mirrors reversals (Day 6): the client key identifies
// one fee charge. A retry with the same key and the same parameters
// returns the original charge with duplicate=true and moves no
// money — in particular it never charges the fee twice. The same
// key with different parameters is ErrFeeKeyReused. The underlying
// transaction's key is namespaced ("fee:<client key>") so it cannot
// collide with a plain posting key.
//
// Durability: one journal record (transaction_with_fee) carries the
// charge, the rule snapshot and the balanced entries, appended and
// fsynced before any balance moves, exactly like a reversal.
// Recovery recomputes the fee from the recorded rule and principal
// and refuses a record whose fee or entries do not match, so a
// tampered or corrupt journal cannot quietly rewrite what was
// charged. What is NOT wired yet is stated in docs/fees.md: there
// is no HTTP endpoint and no Postgres implementation of fee charges
// (the pgstore has no fee table); journal/in-memory mode is the
// whole of Day 9, and no other mode is claimed.

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/money"
	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

// RoundingMode decides how the percentage part of a fee lands on a
// whole minor unit. It applies only to principal*bps/10000; the
// fixed part and the clamps are exact integers already.
type RoundingMode string

const (
	// RoundingHalfUp rounds to the nearest minor unit, halves away
	// from zero (amounts here are never negative, so: 2.5 -> 3).
	// The empty mode means half-up, so the zero FeeRule behaves the
	// way most fee schedules are written; the charge records the
	// resolved mode, never the empty string.
	RoundingHalfUp RoundingMode = "half_up"
	// RoundingFloor truncates toward zero: the platform never
	// collects a fraction of a minor unit it rounded up itself.
	RoundingFloor RoundingMode = "floor"
	// RoundingCeil rounds any fraction up to a whole minor unit:
	// a non-zero percentage of a non-zero principal always collects
	// at least one minor unit (before clamps).
	RoundingCeil RoundingMode = "ceil"
)

// MaxBasisPoints caps a fee rule at 100% of principal. A rule above
// that is a configuration error, not a pricing decision — a platform
// charging more than the payment itself has mis-typed a number, and
// failing loudly beats collecting it.
const MaxBasisPoints = 10_000

var (
	// ErrInvalidFeeRule: the rule itself is malformed — negative
	// basis points or fixed amount, basis points over 100%, a
	// minimum above the maximum, an unknown rounding mode, or a
	// missing/invalid currency.
	ErrInvalidFeeRule = errors.New("invalid fee rule")
	// ErrInvalidFeePrincipal: the principal a fee is charged on
	// must be positive minor units.
	ErrInvalidFeePrincipal = errors.New("fee principal must be positive")
	// ErrFeeSameAccount: payer, payee and fee account must be three
	// distinct accounts (see the file comment).
	ErrFeeSameAccount = errors.New("payer, payee and fee account must be distinct")
	// ErrFeeKeyReused: the idempotency key already identifies a fee
	// charge with different parameters (or, defensively, a
	// transaction squatting in the fee key namespace).
	ErrFeeKeyReused = errors.New("fee idempotency key already used with different parameters")
	// ErrUnknownFeeCharge: no fee charge with that ID here.
	ErrUnknownFeeCharge = errors.New("unknown fee charge")
	// ErrFeeOverflow: principal+fee (or the fee itself, unclamped)
	// does not fit in int64 minor units. Rejected, never wrapped:
	// a wrapped debit would credit the payer instead of charging
	// them, which is the worst silent failure a ledger can have.
	ErrFeeOverflow = errors.New("fee amount overflows int64 minor units")
)

// FeeRule is one configurable fee schedule, scoped to a currency.
// BasisPoints and FixedMinor combine (either may be zero: a pure
// percentage, a pure flat fee, or — both zero and no minimum — a
// zero fee). MinMinor and MaxMinor clamp the summed fee; 0 means
// "no clamp on that side", which loses nothing: a minimum of 0
// never binds, and forcing a fee to exactly 0 is what a zero rule
// already says. A maximum below the minimum is rejected rather
// than resolved by an arbitrary precedence.
type FeeRule struct {
	Currency    string
	BasisPoints int64 // 0..MaxBasisPoints; 250 = 2.5%
	FixedMinor  int64 // minor units, >= 0
	MinMinor    int64 // minor units, 0 = no minimum
	MaxMinor    int64 // minor units, 0 = no maximum
	Rounding    RoundingMode
}

// normalized returns the rule with the default rounding mode made
// explicit, so stored charges and idempotent-retry comparison never
// depend on whether the caller spelled the default out.
func (r FeeRule) normalized() FeeRule {
	if r.Rounding == "" {
		r.Rounding = RoundingHalfUp
	}
	return r
}

// Validate checks the rule's shape without any store state: a real
// currency, non-negative parts, basis points within 100%, clamps
// not inverted, a known rounding mode. Shared by the live path and
// journal recovery so the two cannot drift.
func (r FeeRule) Validate() error {
	if err := money.ValidateCurrency(r.Currency); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidFeeRule, err)
	}
	if r.BasisPoints < 0 || r.BasisPoints > MaxBasisPoints {
		return fmt.Errorf("%w: basis points %d outside 0..%d",
			ErrInvalidFeeRule, r.BasisPoints, MaxBasisPoints)
	}
	if r.FixedMinor < 0 {
		return fmt.Errorf("%w: fixed fee %d is negative", ErrInvalidFeeRule, r.FixedMinor)
	}
	if r.MinMinor < 0 {
		return fmt.Errorf("%w: minimum fee %d is negative", ErrInvalidFeeRule, r.MinMinor)
	}
	if r.MaxMinor < 0 {
		return fmt.Errorf("%w: maximum fee %d is negative", ErrInvalidFeeRule, r.MaxMinor)
	}
	if r.MaxMinor > 0 && r.MinMinor > r.MaxMinor {
		return fmt.Errorf("%w: minimum fee %d exceeds maximum fee %d",
			ErrInvalidFeeRule, r.MinMinor, r.MaxMinor)
	}
	switch r.Rounding {
	case "", RoundingHalfUp, RoundingFloor, RoundingCeil:
	default:
		return fmt.Errorf("%w: unknown rounding mode %q", ErrInvalidFeeRule, r.Rounding)
	}
	return nil
}

// CalculateFee is the fee a rule charges on a principal, in minor
// units: round(principal*bps/10000) + fixed, clamped to
// [MinMinor, MaxMinor] where those are set.
//
// The percentage is computed with math/big: principal can be near
// math.MaxInt64 and bps up to 10000, so the product needs up to
// ~77 bits and int64 multiplication would overflow before the
// division could bring it back down. big.Int keeps the arithmetic
// obviously correct; a fee calculation is not a hot loop, and the
// alternative (128-bit mul/div via math/bits) is exactly the kind
// of cleverness that hides an off-by-one in the remainder. The
// result is range-checked before it returns: an unclamped fee that
// does not fit int64 is ErrFeeOverflow, but a maximum clamp is
// applied first, so a huge fixed fee capped by MaxMinor is a valid
// rule that simply always charges the cap.
func CalculateFee(principal int64, rule FeeRule) (int64, error) {
	if principal <= 0 {
		return 0, ErrInvalidFeePrincipal
	}
	if err := rule.Validate(); err != nil {
		return 0, err
	}
	rule = rule.normalized()

	// percentage = principal * bps / 10000, rounded per the mode.
	// All operands are non-negative, so quotient/remainder rounding
	// needs no sign cases.
	product := new(big.Int).Mul(big.NewInt(principal), big.NewInt(rule.BasisPoints))
	quotient, remainder := new(big.Int), new(big.Int)
	quotient.QuoRem(product, big.NewInt(10_000), remainder)
	switch rule.Rounding {
	case RoundingFloor:
		// Truncation is already the answer.
	case RoundingCeil:
		if remainder.Sign() > 0 {
			quotient.Add(quotient, big.NewInt(1))
		}
	case RoundingHalfUp:
		// remainder/10000 >= 1/2  <=>  2*remainder >= 10000.
		if new(big.Int).Lsh(remainder, 1).Cmp(big.NewInt(10_000)) >= 0 {
			quotient.Add(quotient, big.NewInt(1))
		}
	}

	fee := new(big.Int).Add(quotient, big.NewInt(rule.FixedMinor))
	if rule.MinMinor > 0 && fee.Cmp(big.NewInt(rule.MinMinor)) < 0 {
		fee.SetInt64(rule.MinMinor)
	}
	if rule.MaxMinor > 0 && fee.Cmp(big.NewInt(rule.MaxMinor)) > 0 {
		fee.SetInt64(rule.MaxMinor)
	}
	if !fee.IsInt64() {
		return 0, ErrFeeOverflow
	}
	return fee.Int64(), nil
}

// FeeCharge is one applied fee: the rule snapshot it was charged
// under, the principal, the fee, and the balanced transaction that
// moved the money. Entries are that transaction's entries in posted
// order — two entries when Fee is 0 (no fee line), three otherwise.
// Total is Principal+Fee, what the payer was actually debited; it
// is stored rather than recomputed so a reader never has to trust
// their own addition against the journal.
type FeeCharge struct {
	ID             string
	TransactionID  string
	IdempotencyKey string // client fee key
	PayerID        string
	PayeeID        string
	FeeAccountID   string
	Currency       string
	Principal      int64 // minor units, credited to the payee in full
	Fee            int64 // minor units, credited to the fee account
	Total          int64 // Principal + Fee, debited from the payer
	Rule           FeeRule
	Entries        []Entry
	CreatedAt      time.Time
}

// PostWithFeeRequest is one payment with a fee on top. Currency is
// not a separate field: the rule is currency-scoped and all three
// accounts must match it, so a request can never disagree with
// itself about what currency moved.
type PostWithFeeRequest struct {
	IdempotencyKey string
	PayerID        string
	PayeeID        string
	FeeAccountID   string
	Principal      int64 // minor units, must be > 0
	Rule           FeeRule
}

// FeeTxKey namespaces a fee transaction's idempotency key by the
// client's fee key, so it can never collide with a client posting
// key in the shared byKey map. The client's key lives on the
// FeeCharge.
func FeeTxKey(clientKey string) string { return "fee:" + clientKey }

// feeEntriesFor builds the balanced entries for a charge. The fee
// entry exists only when the fee is non-zero (see the file
// comment); the payer's debit is the total either way.
func feeEntriesFor(payer, payee, feeAccount string, principal, fee int64) []Entry {
	entries := []Entry{
		{Account: payer, Amount: -(principal + fee)},
		{Account: payee, Amount: principal},
	}
	if fee > 0 {
		entries = append(entries, Entry{Account: feeAccount, Amount: fee})
	}
	return entries
}

// sameFeeRequest is the idempotent-retry test: every parameter that
// decides where money goes or how much moves must match, with the
// rounding default resolved on both sides.
func sameFeeRequest(c FeeCharge, req PostWithFeeRequest) bool {
	return c.PayerID == req.PayerID &&
		c.PayeeID == req.PayeeID &&
		c.FeeAccountID == req.FeeAccountID &&
		c.Principal == req.Principal &&
		c.Rule == req.Rule.normalized()
}

// PostWithFee posts a payment and its fee as one balanced
// transaction (payer debited principal+fee, payee credited
// principal, fee account credited the fee as its own entry). A
// retry with the same key and parameters returns the original
// charge with duplicate=true; the same key with different
// parameters is ErrFeeKeyReused.
//
// The held-funds guard applies exactly as in Post: the payer's
// total debit may not spend funds an active hold has reserved. The
// payer may otherwise go negative (Day 1 semantics: the ledger
// records obligations; whether the payer is good for them is a
// limits decision, Day 11, not a posting rule).
func (l *Ledger) PostWithFee(req PostWithFeeRequest) (FeeCharge, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if req.IdempotencyKey == "" {
		return FeeCharge{}, false, ErrEmptyIdempotencyKey
	}
	if id, ok := l.feeByKey[req.IdempotencyKey]; ok {
		c := l.fees[id]
		if !sameFeeRequest(*c, req) {
			return FeeCharge{}, false, fmt.Errorf("%w: %s", ErrFeeKeyReused, c.ID)
		}
		return *c, true, nil
	}
	// A plain posting squatting in the fee namespace must not be
	// mistaken for this charge, and the charge cannot proceed under
	// a key whose transaction slot is taken.
	if _, taken := l.byKey[FeeTxKey(req.IdempotencyKey)]; taken {
		return FeeCharge{}, false, fmt.Errorf("%w: key namespace collision", ErrFeeKeyReused)
	}
	if req.Principal <= 0 {
		return FeeCharge{}, false, ErrInvalidFeePrincipal
	}
	if err := req.Rule.Validate(); err != nil {
		return FeeCharge{}, false, err
	}
	if req.PayerID == req.PayeeID || req.PayerID == req.FeeAccountID ||
		req.PayeeID == req.FeeAccountID {
		return FeeCharge{}, false, fmt.Errorf("%w: payer %q, payee %q, fee account %q",
			ErrFeeSameAccount, req.PayerID, req.PayeeID, req.FeeAccountID)
	}
	for _, account := range []string{req.PayerID, req.PayeeID, req.FeeAccountID} {
		acc, ok := l.accounts[account]
		if !ok {
			return FeeCharge{}, false, fmt.Errorf("%w: %s", ErrUnknownAccount, account)
		}
		if acc.Currency != req.Rule.Currency {
			return FeeCharge{}, false, fmt.Errorf("%w: %s is %s, fee rule is %s",
				ErrCurrencyMismatch, account, acc.Currency, req.Rule.Currency)
		}
	}
	fee, err := CalculateFee(req.Principal, req.Rule)
	if err != nil {
		return FeeCharge{}, false, err
	}
	if fee > math.MaxInt64-req.Principal {
		return FeeCharge{}, false, ErrFeeOverflow
	}
	entries := feeEntriesFor(req.PayerID, req.PayeeID, req.FeeAccountID, req.Principal, fee)

	now := l.now()
	// Held-funds guard, same rule as Post and reversals: expire due
	// holds on touched accounts first, then refuse a debit that
	// would spend reserved funds. Only the payer is debited.
	touched := map[string]bool{req.PayerID: true, req.PayeeID: true, req.FeeAccountID: true}
	if err := l.expireDueLocked(now, touched); err != nil {
		return FeeCharge{}, false, err
	}
	if held := l.heldLocked(req.PayerID); held > 0 &&
		l.balances[req.PayerID]-(req.Principal+fee) < held {
		return FeeCharge{}, false, fmt.Errorf(
			"%w: posting with fee would spend funds reserved by active holds on %s",
			ErrInsufficientAvailable, req.PayerID)
	}

	c := &FeeCharge{
		ID:             fmt.Sprintf("fee_%06d", l.feeSeq+1),
		TransactionID:  fmt.Sprintf("tx_%06d", l.seq+1),
		IdempotencyKey: req.IdempotencyKey,
		PayerID:        req.PayerID,
		PayeeID:        req.PayeeID,
		FeeAccountID:   req.FeeAccountID,
		Currency:       req.Rule.Currency,
		Principal:      req.Principal,
		Fee:            fee,
		Total:          req.Principal + fee,
		Rule:           req.Rule.normalized(),
		Entries:        entries,
		CreatedAt:      now,
	}
	// One journal record for charge + rule snapshot + money
	// movement: recovery either sees the whole fee or none of it.
	if l.wal != nil {
		rec := store.Record{
			Type:           store.RecordTransactionWithFee,
			FeeChargeID:    c.ID,
			AccountID:      c.PayerID,
			DestinationID:  c.PayeeID,
			FeeAccountID:   c.FeeAccountID,
			TxID:           c.TransactionID,
			IdempotencyKey: c.IdempotencyKey,
			Currency:       c.Currency,
			Amount:         c.Principal,
			FeeAmount:      c.Fee,
			FeeRule: &store.FeeRule{
				BasisPoints: c.Rule.BasisPoints,
				FixedMinor:  c.Rule.FixedMinor,
				MinMinor:    c.Rule.MinMinor,
				MaxMinor:    c.Rule.MaxMinor,
				Rounding:    string(c.Rule.Rounding),
			},
			Entries:   make([]store.Entry, len(entries)),
			Timestamp: now,
		}
		for i, e := range entries {
			rec.Entries[i] = store.Entry{Account: e.Account, Amount: e.Amount}
		}
		if err := l.wal.Append(rec); err != nil {
			return FeeCharge{}, false, fmt.Errorf("journal transaction_with_fee: %w", err)
		}
	}
	l.applyFeeChargeLocked(c)
	return *c, false, nil
}

// applyFeeChargeLocked folds a validated charge into memory: the
// transaction joins the journal, balances move, the charge is
// indexed by ID, client key and transaction ID. Caller holds mu
// (or is recovery, before the ledger is shared) and has already
// journaled the record when a WAL is attached.
func (l *Ledger) applyFeeChargeLocked(c *FeeCharge) {
	for _, e := range c.Entries {
		l.balances[e.Account] += e.Amount
	}
	l.journal = append(l.journal, Transaction{
		ID:             c.TransactionID,
		IdempotencyKey: FeeTxKey(c.IdempotencyKey),
		Currency:       c.Currency,
		Entries:        append([]Entry(nil), c.Entries...),
		CreatedAt:      c.CreatedAt,
	})
	l.byKey[FeeTxKey(c.IdempotencyKey)] = c.TransactionID
	l.fees[c.ID] = c
	l.feeByKey[c.IdempotencyKey] = c.ID
	l.feeByTx[c.TransactionID] = c.ID
	if seq, err := parseTxSeq(c.TransactionID); err == nil && seq > l.seq {
		l.seq = seq
	}
	if seq, err := parseFeeSeq(c.ID); err == nil && seq > l.feeSeq {
		l.feeSeq = seq
	}
}

// GetFeeCharge returns one fee charge by ID.
func (l *Ledger) GetFeeCharge(feeChargeID string) (FeeCharge, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c, ok := l.fees[feeChargeID]
	if !ok {
		return FeeCharge{}, fmt.Errorf("%w: %s", ErrUnknownFeeCharge, feeChargeID)
	}
	return *c, nil
}

// applyRecoveredFee folds one transaction_with_fee record back into
// memory during recovery, re-checking every invariant the live path
// checked — including recomputing the fee from the recorded rule
// and principal, so the journal cannot carry a fee the rule would
// not have charged. The held-funds guard is not re-checked,
// matching transaction_posted recovery: it ran live, in journal
// order, and replay reproduces history rather than re-litigating it.
func (l *Ledger) applyRecoveredFee(rec store.Record) error {
	if rec.FeeChargeID == "" || rec.IdempotencyKey == "" || rec.FeeRule == nil {
		return errors.New("transaction_with_fee record missing fee charge id, idempotency key or fee rule")
	}
	if _, dup := l.fees[rec.FeeChargeID]; dup {
		return fmt.Errorf("duplicate fee charge %q in journal", rec.FeeChargeID)
	}
	if _, dup := l.feeByKey[rec.IdempotencyKey]; dup {
		return fmt.Errorf("duplicate fee idempotency key %q in journal", rec.IdempotencyKey)
	}
	if _, dup := l.byKey[FeeTxKey(rec.IdempotencyKey)]; dup {
		return fmt.Errorf("fee key %q collides with a transaction in journal", rec.IdempotencyKey)
	}
	rule := FeeRule{
		Currency:    rec.Currency,
		BasisPoints: rec.FeeRule.BasisPoints,
		FixedMinor:  rec.FeeRule.FixedMinor,
		MinMinor:    rec.FeeRule.MinMinor,
		MaxMinor:    rec.FeeRule.MaxMinor,
		Rounding:    RoundingMode(rec.FeeRule.Rounding),
	}
	if err := rule.Validate(); err != nil {
		return err
	}
	if rec.AccountID == rec.DestinationID || rec.AccountID == rec.FeeAccountID ||
		rec.DestinationID == rec.FeeAccountID {
		return fmt.Errorf("%w in journal: payer %q, payee %q, fee account %q",
			ErrFeeSameAccount, rec.AccountID, rec.DestinationID, rec.FeeAccountID)
	}
	for _, account := range []string{rec.AccountID, rec.DestinationID, rec.FeeAccountID} {
		acc, ok := l.accounts[account]
		if !ok {
			return fmt.Errorf("%w: %s in journal", ErrUnknownAccount, account)
		}
		if acc.Currency != rec.Currency {
			return fmt.Errorf("%w: %s is %s in journal", ErrCurrencyMismatch, account, acc.Currency)
		}
	}
	fee, err := CalculateFee(rec.Amount, rule)
	if err != nil {
		return err
	}
	if fee != rec.FeeAmount {
		return fmt.Errorf("transaction_with_fee record for %s charges fee %d, rule computes %d",
			rec.FeeChargeID, rec.FeeAmount, fee)
	}
	if fee > math.MaxInt64-rec.Amount {
		return ErrFeeOverflow
	}
	expected := feeEntriesFor(rec.AccountID, rec.DestinationID, rec.FeeAccountID, rec.Amount, fee)
	if len(rec.Entries) != len(expected) {
		return fmt.Errorf("transaction_with_fee record for %s does not match the fee entries", rec.FeeChargeID)
	}
	for i, e := range expected {
		if rec.Entries[i].Account != e.Account || rec.Entries[i].Amount != e.Amount {
			return fmt.Errorf("transaction_with_fee record for %s does not match the fee entries", rec.FeeChargeID)
		}
	}
	if _, err := parseTxSeq(rec.TxID); err != nil {
		return err
	}
	if _, err := parseFeeSeq(rec.FeeChargeID); err != nil {
		return err
	}
	l.applyFeeChargeLocked(&FeeCharge{
		ID:             rec.FeeChargeID,
		TransactionID:  rec.TxID,
		IdempotencyKey: rec.IdempotencyKey,
		PayerID:        rec.AccountID,
		PayeeID:        rec.DestinationID,
		FeeAccountID:   rec.FeeAccountID,
		Currency:       rec.Currency,
		Principal:      rec.Amount,
		Fee:            fee,
		Total:          rec.Amount + fee,
		Rule:           rule.normalized(),
		Entries:        expected,
		CreatedAt:      rec.Timestamp,
	})
	return nil
}

func parseFeeSeq(feeChargeID string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(feeChargeID, "fee_"))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("malformed fee charge id %q in journal", feeChargeID)
	}
	return n, nil
}
