package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
	"github.com/bashmohandes-ahmed/payledger/internal/outbox"
)

// OpenAccount creates an account and its zero balance row in one
// transaction, enqueueing the account_opened outbox event in the
// same transaction (Day 4). Opening an existing ID is
// ledger.ErrAccountExists, matching the in-memory ledger's
// semantics exactly, and enqueues nothing.
func (s *Store) OpenAccount(ctx context.Context, id, currency string) error {
	created, err := s.ensureAccount(ctx, id, currency, true)
	if err != nil {
		return err
	}
	if !created {
		return fmt.Errorf("%w: %s", ledger.ErrAccountExists, id)
	}
	return nil
}

// EnsureAccount is OpenAccount for idempotent flows (journal import):
// an account that already exists with the same currency is success
// with created=false; the same ID in a different currency is a real
// conflict and returns ledger.ErrCurrencyMismatch, because silently
// reusing it would post money into the wrong currency.
func (s *Store) EnsureAccount(ctx context.Context, id, currency string) (created bool, err error) {
	// No outbox event (journal import): the account was opened and
	// acknowledged in the journal era, not just now.
	return s.ensureAccount(ctx, id, currency, false)
}

func (s *Store) ensureAccount(ctx context.Context, id, currency string, emitOutbox bool) (bool, error) {
	if err := ValidateAccount(id, currency); err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin open account: %w", MapError(err))
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, queryInsertAccount, id, currency)
	if err != nil {
		return false, fmt.Errorf("insert account %s: %w", id, MapError(err))
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("insert account %s: %w", id, err)
	}
	if n == 1 {
		// Balance row in the same transaction: an account must never
		// exist without somewhere for its balance to live.
		if _, err := tx.ExecContext(ctx, queryInsertBalanceRow, id, currency); err != nil {
			return false, fmt.Errorf("insert balance row for %s: %w", id, MapError(err))
		}
		if emitOutbox {
			ev, err := outbox.NewAccountOpened(id, currency, time.Now().UTC())
			if err != nil {
				return false, err
			}
			if err := enqueueOutboxTx(ctx, tx, ev); err != nil {
				return false, err
			}
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("commit open account %s: %w", id, MapError(err))
		}
		return true, nil
	}

	// Already existed: confirm it is the same account we meant.
	var existing string
	err = tx.QueryRowContext(ctx, queryGetAccount, id).Scan(new(string), &existing)
	if err != nil {
		return false, fmt.Errorf("read existing account %s: %w", id, MapError(err))
	}
	if existing != currency {
		return false, fmt.Errorf("%w: %s is %s, not %s",
			ledger.ErrCurrencyMismatch, id, existing, currency)
	}
	// Self-heal a missing balance row (account created outside the
	// store) so later postings and reads behave uniformly.
	if _, err := tx.ExecContext(ctx, queryInsertBalanceRow, id, currency); err != nil {
		return false, fmt.Errorf("insert balance row for %s: %w", id, MapError(err))
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit ensure account %s: %w", id, MapError(err))
	}
	return false, nil
}

// GetAccount returns one account, or ledger.ErrUnknownAccount.
func (s *Store) GetAccount(ctx context.Context, id string) (ledger.Account, error) {
	var acc ledger.Account
	err := s.db.QueryRowContext(ctx, queryGetAccount, id).Scan(&acc.ID, &acc.Currency)
	if errors.Is(err, sql.ErrNoRows) {
		return ledger.Account{}, fmt.Errorf("%w: %s", ledger.ErrUnknownAccount, id)
	}
	if err != nil {
		return ledger.Account{}, fmt.Errorf("get account %s: %w", id, MapError(err))
	}
	return acc, nil
}
