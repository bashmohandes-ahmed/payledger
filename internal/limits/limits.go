// Package limits is PayLedger's velocity-limit and fraud-review
// core (Day 11): per-account rules evaluated before money moves,
// with a hold-for-review state instead of a binary allow/deny.
//
// The design choices that matter:
//
//   - Three outcomes, not two. Allow posts now; Deny never posts;
//     Hold parks the payment for a human (or a stronger check)
//     without losing it. A system with only allow/deny either
//     blocks good customers at the first odd transaction or lets
//     fraud through to avoid doing so.
//   - Velocity is a sliding window over recorded attempts, in
//     count and in amount. Allowed and held attempts are recorded
//     (a held payment is still exposure until rejected); attempts
//     denied by velocity itself are not re-recorded, so a blocked
//     attacker cannot keep the window full forever by retrying.
//   - Evaluation is idempotent per key, mirroring the ledger:
//     retrying the same request returns the original decision and
//     records nothing twice; reusing the key for different
//     parameters is an error, not a silent second evaluation.
//   - Time is supplied by the caller on every call. The engine
//     never reads the wall clock, so decisions replay exactly in
//     tests and audits — the same rule the FX quote window uses.
//   - Amounts are int64 minor units; window sums are checked with
//     subtraction against the cap so a near-MaxInt64 attempt cannot
//     wrap the total negative and slip under the limit.
//
// What this package is not: a fraud model. Rules are explicit,
// configurable thresholds; scoring, device signals and ML belong
// to a later integration and are not claimed. State is in-memory:
// velocity history and the review queue do not survive a restart,
// and no journal/Postgres wiring is claimed yet.
package limits

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/money"
)

var (
	ErrInvalidRule      = errors.New("invalid limit rule")
	ErrInvalidRequest   = errors.New("invalid limit request")
	ErrKeyReused        = errors.New("limit idempotency key reused with different parameters")
	ErrUnknownReview    = errors.New("unknown review item")
	ErrReviewResolved   = errors.New("review item already resolved")
	ErrReviewExpired    = errors.New("review item expired")
	ErrCurrencyMismatch = errors.New("currency does not match the account rule")
)

// Outcome is the decision for one evaluated payment.
type Outcome string

const (
	Allow Outcome = "allow"
	Hold  Outcome = "hold_for_review"
	Deny  Outcome = "deny"
)

// Reason names the rule that produced a Hold or Deny. Reasons are
// stable strings: they end up in logs, dashboards and customer
// explanations, so they are part of the contract, not prose.
type Reason string

const (
	ReasonSingleCap   Reason = "single_transaction_cap"
	ReasonVelocityCnt Reason = "velocity_count"
	ReasonVelocityAmt Reason = "velocity_amount"
	ReasonHoldAbove   Reason = "hold_above_threshold"
)

// Rule is one account's limits. Zero disables a check, except
// Window, which must be positive whenever a velocity check is on.
// HoldAboveMinor parks large-but-legal payments for review; it is
// checked after the deny rules, so a payment that breaks a hard
// cap is denied, never merely held.
type Rule struct {
	AccountID      string
	Currency       string
	MaxSingleMinor int64         // hard cap per payment; 0 = none
	HoldAboveMinor int64         // hold at or above this; 0 = none
	Window         time.Duration // sliding velocity window
	MaxCount       int           // max recorded attempts per window; 0 = none
	MaxAmountMinor int64         // max recorded amount per window; 0 = none
	ReviewTTL      time.Duration // how long a hold stays actionable; 0 = 24h
}

func (r Rule) validate() error {
	if strings.TrimSpace(r.AccountID) == "" {
		return fmt.Errorf("%w: account id is empty", ErrInvalidRule)
	}
	if err := money.ValidateCurrency(r.Currency); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRule, err)
	}
	for name, v := range map[string]int64{
		"MaxSingleMinor": r.MaxSingleMinor,
		"HoldAboveMinor": r.HoldAboveMinor,
		"MaxAmountMinor": r.MaxAmountMinor,
	} {
		if v < 0 {
			return fmt.Errorf("%w: %s must not be negative", ErrInvalidRule, name)
		}
	}
	if r.MaxCount < 0 {
		return fmt.Errorf("%w: MaxCount must not be negative", ErrInvalidRule)
	}
	if (r.MaxCount > 0 || r.MaxAmountMinor > 0) && r.Window <= 0 {
		return fmt.Errorf("%w: velocity checks need a positive Window", ErrInvalidRule)
	}
	if r.Window < 0 || r.ReviewTTL < 0 {
		return fmt.Errorf("%w: durations must not be negative", ErrInvalidRule)
	}
	if r.HoldAboveMinor > 0 && r.MaxSingleMinor > 0 && r.HoldAboveMinor > r.MaxSingleMinor {
		// Everything at the hold threshold would be denied first;
		// the hold could never fire. That is a configuration error,
		// not a policy.
		return fmt.Errorf("%w: HoldAboveMinor exceeds MaxSingleMinor; hold could never fire", ErrInvalidRule)
	}
	return nil
}

// Request is one payment offered for evaluation.
type Request struct {
	Key         string // idempotency key, scoped per account
	AccountID   string
	Currency    string
	AmountMinor int64
	At          time.Time
}

// Decision is the outcome of Evaluate. ReviewID is set only for
// Hold. Reasons is empty for Allow.
type Decision struct {
	Outcome  Outcome
	Reasons  []Reason
	ReviewID string
}

// ReviewState is the lifecycle of a held payment.
type ReviewState string

const (
	ReviewPending  ReviewState = "pending"
	ReviewApproved ReviewState = "approved"
	ReviewRejected ReviewState = "rejected"
	ReviewExpired  ReviewState = "expired"
)

// ReviewItem is one held payment awaiting a decision.
type ReviewItem struct {
	ID          string
	AccountID   string
	Currency    string
	AmountMinor int64
	Reasons     []Reason
	CreatedAt   time.Time
	ExpiresAt   time.Time
	State       ReviewState
	ResolvedAt  time.Time // zero while pending
}

type attempt struct {
	at     time.Time
	amount int64
}

type seenRequest struct {
	req      Request
	decision Decision
}

// Engine evaluates payments against per-account rules. Safe for
// concurrent use; one mutex serialises evaluation so two parallel
// payments cannot both pass a velocity check that only one fits.
type Engine struct {
	mu       sync.Mutex
	rules    map[string]Rule
	attempts map[string][]attempt
	seen     map[string]seenRequest // account + "\x00" + key
	reviews  map[string]*ReviewItem
	seq      int
}

func NewEngine() *Engine {
	return &Engine{
		rules:    make(map[string]Rule),
		attempts: make(map[string][]attempt),
		seen:     make(map[string]seenRequest),
		reviews:  make(map[string]*ReviewItem),
	}
}

// SetRule installs or replaces an account's rule. Replacing a rule
// does not rewrite recorded attempts or pending reviews: history
// stays what it was, new payments get the new policy.
func (e *Engine) SetRule(r Rule) error {
	if err := r.validate(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rules[r.AccountID] = r
	return nil
}

// Evaluate decides one payment. An account with no rule is allowed
// (limits are opt-in per account; the ledger's own guards still
// apply) — but the attempt is still recorded under no window, i.e.
// not recorded at all, so enabling a rule later starts clean.
func (e *Engine) Evaluate(req Request) (Decision, error) {
	if strings.TrimSpace(req.Key) == "" || strings.TrimSpace(req.AccountID) == "" {
		return Decision{}, fmt.Errorf("%w: key and account id are required", ErrInvalidRequest)
	}
	if req.AmountMinor <= 0 {
		return Decision{}, fmt.Errorf("%w: amount must be positive minor units", ErrInvalidRequest)
	}
	if req.At.IsZero() {
		return Decision{}, fmt.Errorf("%w: At is required (engine never reads the wall clock)", ErrInvalidRequest)
	}
	if err := money.ValidateCurrency(req.Currency); err != nil {
		return Decision{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	seenKey := req.AccountID + "\x00" + req.Key
	if prev, ok := e.seen[seenKey]; ok {
		if prev.req.Currency != req.Currency || prev.req.AmountMinor != req.AmountMinor {
			return Decision{}, ErrKeyReused
		}
		return prev.decision, nil
	}

	rule, hasRule := e.rules[req.AccountID]
	decision := Decision{Outcome: Allow}
	if hasRule {
		if rule.Currency != req.Currency {
			return Decision{}, fmt.Errorf("%w: rule is %s, request is %s",
				ErrCurrencyMismatch, rule.Currency, req.Currency)
		}
		decision = e.decideLocked(rule, req)
	}

	if decision.Outcome != Deny && hasRule && (rule.MaxCount > 0 || rule.MaxAmountMinor > 0) {
		e.attempts[req.AccountID] = append(e.attempts[req.AccountID],
			attempt{at: req.At, amount: req.AmountMinor})
	}
	if decision.Outcome == Hold {
		ttl := rule.ReviewTTL
		if ttl == 0 {
			ttl = 24 * time.Hour
		}
		e.seq++
		id := fmt.Sprintf("rev-%d", e.seq)
		e.reviews[id] = &ReviewItem{
			ID: id, AccountID: req.AccountID, Currency: req.Currency,
			AmountMinor: req.AmountMinor, Reasons: decision.Reasons,
			CreatedAt: req.At, ExpiresAt: req.At.Add(ttl),
			State: ReviewPending,
		}
		decision.ReviewID = id
	}
	e.seen[seenKey] = seenRequest{req: req, decision: decision}
	return decision, nil
}

func (e *Engine) decideLocked(rule Rule, req Request) Decision {
	if rule.MaxSingleMinor > 0 && req.AmountMinor > rule.MaxSingleMinor {
		return Decision{Outcome: Deny, Reasons: []Reason{ReasonSingleCap}}
	}
	if rule.MaxCount > 0 || rule.MaxAmountMinor > 0 {
		cutoff := req.At.Add(-rule.Window)
		kept := e.attempts[req.AccountID][:0]
		var count int
		var sum int64
		for _, a := range e.attempts[req.AccountID] {
			// Window is (At-Window, At]: an attempt exactly one
			// window old no longer counts.
			if a.at.After(cutoff) && !a.at.After(req.At) {
				kept = append(kept, a)
				count++
				// Cap the running sum at the limit instead of
				// adding blindly: amounts near MaxInt64 must not
				// wrap the total under the cap.
				if rule.MaxAmountMinor > 0 && sum <= rule.MaxAmountMinor {
					if a.amount > rule.MaxAmountMinor-sum {
						sum = rule.MaxAmountMinor + 1
					} else {
						sum += a.amount
					}
				}
			} else if a.at.After(req.At) {
				kept = append(kept, a) // future-dated; keep, don't count yet
			}
		}
		e.attempts[req.AccountID] = kept
		if rule.MaxCount > 0 && count >= rule.MaxCount {
			return Decision{Outcome: Deny, Reasons: []Reason{ReasonVelocityCnt}}
		}
		if rule.MaxAmountMinor > 0 &&
			(sum > rule.MaxAmountMinor || req.AmountMinor > rule.MaxAmountMinor-sum) {
			return Decision{Outcome: Deny, Reasons: []Reason{ReasonVelocityAmt}}
		}
	}
	if rule.HoldAboveMinor > 0 && req.AmountMinor >= rule.HoldAboveMinor {
		return Decision{Outcome: Hold, Reasons: []Reason{ReasonHoldAbove}}
	}
	return Decision{Outcome: Allow}
}

// Resolve approves or rejects a held payment. Approving releases
// it to post (the caller posts; this package moves no money).
// Rejecting also releases its velocity reservation, because the
// payment will never happen — leaving it counted would punish the
// account for a payment the platform itself refused. Approving
// keeps the reservation: the money is going out.
func (e *Engine) Resolve(reviewID string, approve bool, at time.Time) (ReviewItem, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	item, ok := e.reviews[reviewID]
	if !ok {
		return ReviewItem{}, ErrUnknownReview
	}
	if item.State != ReviewPending {
		return ReviewItem{}, fmt.Errorf("%w: %s is %s", ErrReviewResolved, reviewID, item.State)
	}
	if !at.Before(item.ExpiresAt) {
		item.State = ReviewExpired
		item.ResolvedAt = at
		e.releaseLocked(item)
		return *item, ErrReviewExpired
	}
	if approve {
		item.State = ReviewApproved
	} else {
		item.State = ReviewRejected
		e.releaseLocked(item)
	}
	item.ResolvedAt = at
	return *item, nil
}

// releaseLocked removes one matching recorded attempt for a
// rejected/expired hold. Attempts are fungible (same account,
// amount, time), so removing the first exact match is correct.
func (e *Engine) releaseLocked(item *ReviewItem) {
	list := e.attempts[item.AccountID]
	for i, a := range list {
		if a.at.Equal(item.CreatedAt) && a.amount == item.AmountMinor {
			e.attempts[item.AccountID] = append(list[:i], list[i+1:]...)
			return
		}
	}
}

// PendingReviews lists actionable holds for one account, oldest
// first. Expired-but-unresolved items are reported as expired and
// their reservations released, so the queue never shows work that
// can no longer be approved.
func (e *Engine) PendingReviews(accountID string, at time.Time) []ReviewItem {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []ReviewItem
	for _, item := range e.reviews {
		if item.AccountID != accountID || item.State != ReviewPending {
			continue
		}
		if !at.Before(item.ExpiresAt) {
			item.State = ReviewExpired
			item.ResolvedAt = at
			e.releaseLocked(item)
			continue
		}
		out = append(out, *item)
	}
	// Map order is random; the queue contract is oldest first.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].CreatedAt.Before(out[j-1].CreatedAt); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
