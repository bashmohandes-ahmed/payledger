package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

// AccountBalance is one account's maintained balance.
type AccountBalance struct {
	AccountID string
	Currency  string
	Balance   int64 // minor units
}

// Balance returns the maintained balance in minor units. It is O(1):
// the value was updated in the same transaction as the entries.
// Unknown accounts are ledger.ErrUnknownAccount, never a silent zero —
// a typo'd account ID must not look like an empty account.
func (s *Store) Balance(ctx context.Context, accountID string) (int64, error) {
	var balance int64
	err := s.db.QueryRowContext(ctx, queryBalance, accountID).Scan(&balance)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: %s", ledger.ErrUnknownAccount, accountID)
	}
	if err != nil {
		return 0, fmt.Errorf("balance for %s: %w", accountID, MapError(err))
	}
	return balance, nil
}

// RecomputedBalance derives the balance from entries, the source of
// truth. Slower than Balance (it scans the account's history) and
// meant for verification and reconciliation, not the hot path.
func (s *Store) RecomputedBalance(ctx context.Context, accountID string) (int64, error) {
	var exists bool
	if err := s.db.QueryRowContext(ctx, queryAccountExists, accountID).Scan(&exists); err != nil {
		return 0, fmt.Errorf("check account %s: %w", accountID, MapError(err))
	}
	if !exists {
		return 0, fmt.Errorf("%w: %s", ledger.ErrUnknownAccount, accountID)
	}
	var balance int64
	if err := s.db.QueryRowContext(ctx, queryRecomputedBalance, accountID).Scan(&balance); err != nil {
		return 0, fmt.Errorf("recompute balance for %s: %w", accountID, MapError(err))
	}
	return balance, nil
}

// VerifyBalance compares the maintained balance against the entries
// fold. ok=false means drift: the maintained cache disagrees with the
// source of truth and the entries win. This is the per-account core
// of the Day 22 reconciliation job.
func (s *Store) VerifyBalance(ctx context.Context, accountID string) (maintained, recomputed int64, ok bool, err error) {
	maintained, err = s.Balance(ctx, accountID)
	if err != nil {
		return 0, 0, false, err
	}
	recomputed, err = s.RecomputedBalance(ctx, accountID)
	if err != nil {
		return 0, 0, false, err
	}
	return maintained, recomputed, maintained == recomputed, nil
}

// Balances lists every account's maintained balance, ordered by ID.
// For operators and reconciliation reports; paginate before exposing
// anything like this over an API.
func (s *Store) Balances(ctx context.Context) ([]AccountBalance, error) {
	rows, err := s.db.QueryContext(ctx, queryAllBalances)
	if err != nil {
		return nil, fmt.Errorf("list balances: %w", MapError(err))
	}
	defer rows.Close()

	var out []AccountBalance
	for rows.Next() {
		var b AccountBalance
		if err := rows.Scan(&b.AccountID, &b.Currency, &b.Balance); err != nil {
			return nil, fmt.Errorf("scan balance: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list balances: %w", MapError(err))
	}
	return out, nil
}
