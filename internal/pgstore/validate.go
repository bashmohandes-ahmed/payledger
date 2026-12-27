package pgstore

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
	"github.com/bashmohandes-ahmed/payledger/internal/money"
)

// ValidatePost checks everything about a posting that does not need
// the database: key present, currency supported, entries non-empty,
// non-zero, account IDs present, and summing to exactly zero without
// overflowing. Account existence and per-account currency are checked
// inside the posting transaction, under row locks.
//
// Validating before BEGIN matters operationally: malformed requests
// should not consume a pooled connection or take row locks.
func ValidatePost(key, currency string, entries []ledger.Entry) error {
	if key == "" {
		return ErrEmptyIdempotencyKey
	}
	if err := money.ValidateCurrency(currency); err != nil {
		return err
	}
	if len(entries) == 0 {
		return ledger.ErrEmptyEntries
	}
	var sum int64
	for _, e := range entries {
		if e.Account == "" {
			return ledger.ErrEmptyAccountID
		}
		if e.Amount == 0 {
			return ledger.ErrZeroAmount
		}
		// Checked addition: with unchecked int64 arithmetic a crafted
		// set of entries could wrap around to zero and look balanced.
		if (e.Amount > 0 && sum > math.MaxInt64-e.Amount) ||
			(e.Amount < 0 && sum < math.MinInt64-e.Amount) {
			return ErrAmountOverflow
		}
		sum += e.Amount
	}
	if sum != 0 {
		return fmt.Errorf("%w: entries sum to %d minor units", ledger.ErrUnbalanced, sum)
	}
	return nil
}

// ValidateAccount checks an account-opening request without the DB.
func ValidateAccount(id, currency string) error {
	if id == "" {
		return ledger.ErrEmptyAccountID
	}
	return money.ValidateCurrency(currency)
}

// distinctAccounts returns the sorted set of account IDs in entries.
// Sorted order is load-bearing: posting locks account rows in this
// order, so two concurrent postings touching the same accounts always
// contend in the same sequence and cannot deadlock each other.
func distinctAccounts(entries []ledger.Entry) []string {
	seen := make(map[string]bool, len(entries))
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		if !seen[e.Account] {
			seen[e.Account] = true
			ids = append(ids, e.Account)
		}
	}
	sort.Strings(ids)
	return ids
}

// aggregateByAccount folds entries into one net amount per account, in
// sorted account order, for the maintained-balance update. A
// transaction may legitimately touch one account several times; the
// balance row should move once, by the net.
func aggregateByAccount(entries []ledger.Entry) []ledger.Entry {
	net := make(map[string]int64, len(entries))
	for _, e := range entries {
		net[e.Account] += e.Amount
	}
	ids := distinctAccounts(entries)
	out := make([]ledger.Entry, 0, len(ids))
	for _, id := range ids {
		out = append(out, ledger.Entry{Account: id, Amount: net[id]})
	}
	return out
}

// ValidateReserveHold checks everything about a reservation that
// does not need the database: key present, both accounts named and
// distinct, positive amount, expiry in the future. Account
// existence, currency agreement and available balance are checked
// inside the reserve transaction, under the account row locks —
// available balance is only meaningful while nobody else can change
// it. now is injected so the expiry check is testable.
func ValidateReserveHold(req ledger.ReserveHoldRequest, now time.Time) error {
	if req.IdempotencyKey == "" {
		return ErrEmptyIdempotencyKey
	}
	if req.AccountID == "" || req.DestinationID == "" {
		return ledger.ErrEmptyAccountID
	}
	if req.AccountID == req.DestinationID {
		return ledger.ErrHoldSameAccount
	}
	if req.Amount <= 0 {
		return ledger.ErrInvalidHoldAmount
	}
	if req.ExpiresAt != nil && !req.ExpiresAt.After(now) {
		return ledger.ErrHoldExpiryInPast
	}
	return nil
}

// ValidateCaptureHold checks a capture request's shape. Whether the
// amount fits the hold needs the hold row, so that check lives in
// the capture transaction under the hold's row lock.
func ValidateCaptureHold(holdID, captureKey string, amount int64) error {
	if holdID == "" {
		return ledger.ErrUnknownHold
	}
	if captureKey == "" {
		return ErrEmptyIdempotencyKey
	}
	if amount < 0 {
		return ledger.ErrInvalidHoldAmount
	}
	return nil
}

// ValidateReverseTransaction checks a refund request's shape
// without the database. It delegates to the ledger's validator:
// the rules are pure request shape (key present, original named,
// amount not negative, reason in bounds), and one implementation
// means the two stores cannot drift. Whether the amount fits what
// remains of the original is checked inside the reversal
// transaction, under the account and original-transaction locks.
func ValidateReverseTransaction(req ledger.ReverseTransactionRequest) error {
	return ledger.ValidateReversalRequest(req)
}
