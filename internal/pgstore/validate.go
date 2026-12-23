package pgstore

import (
	"fmt"
	"math"
	"sort"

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
