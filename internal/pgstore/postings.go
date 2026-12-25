package pgstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
	"github.com/bashmohandes-ahmed/payledger/internal/outbox"
)

// Post applies a balanced transaction exactly once per idempotency
// key, in a single database transaction:
//
//  1. lock every touched account row (in ID order, so concurrent
//     postings cannot deadlock) and verify existence + currency;
//  2. insert the transaction with ON CONFLICT (idempotency_key)
//     DO NOTHING — a retry inserts nothing and reads back the
//     original ID with duplicate=true;
//  3. insert all entries in one statement;
//  4. apply the net delta per account to the maintained balances;
//  5. enqueue the transaction_posted outbox event (Day 4);
//  6. commit. The deferred balanced-entries trigger re-checks the
//     zero-sum at commit as defence in depth.
//
// Either all of that commits or none of it does: there is no state
// where entries exist without balances, or a key is consumed without
// its money movement.
func (s *Store) Post(ctx context.Context, key, currency string, entries []ledger.Entry) (txID string, duplicate bool, err error) {
	id, err := newTransactionID()
	if err != nil {
		return "", false, err
	}
	return s.post(ctx, id, key, currency, entries, time.Now().UTC(), true)
}

// PostImported is Post with a caller-supplied transaction ID and
// timestamp, for journal import: history keeps the IDs and times it
// was originally acknowledged with, so references to tx_000001 in
// logs or client records still resolve after the move to Postgres.
func (s *Store) PostImported(ctx context.Context, id, key, currency string, entries []ledger.Entry, createdAt time.Time) (txID string, duplicate bool, err error) {
	if id == "" {
		return "", false, errors.New("imported transaction id is empty")
	}
	// No outbox event: imported history was acknowledged in the
	// journal era. Emitting transaction_posted now would announce
	// old money movement as if it just happened.
	return s.post(ctx, id, key, currency, entries, createdAt, false)
}

func (s *Store) post(ctx context.Context, id, key, currency string, entries []ledger.Entry, createdAt time.Time, emitOutbox bool) (string, bool, error) {
	if err := ValidatePost(key, currency, entries); err != nil {
		return "", false, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, fmt.Errorf("begin posting: %w", MapError(err))
	}
	defer func() { _ = tx.Rollback() }()

	if err := lockAndCheckAccounts(ctx, tx, currency, entries); err != nil {
		return "", false, err
	}
	if emitOutbox {
		if err := checkHoldsGuard(ctx, tx, entries, createdAt); err != nil {
			return "", false, err
		}
	}

	var insertedID string
	err = tx.QueryRowContext(ctx, queryInsertTransaction, id, key, currency, createdAt).Scan(&insertedID)
	if errors.Is(err, sql.ErrNoRows) {
		// Idempotency key already present: this exact posting was
		// applied before. Read back the original ID and report the
		// duplicate; nothing in this transaction is committed.
		var existingID string
		if err := tx.QueryRowContext(ctx, queryTransactionIDByKey, key).Scan(&existingID); err != nil {
			return "", false, fmt.Errorf("read duplicate transaction for key %q: %w", key, MapError(err))
		}
		return existingID, true, nil
	}
	if err != nil {
		if IsUniqueViolation(err) {
			// Not the key (that is ON CONFLICT-handled): the ID itself
			// is taken by a different transaction.
			return "", false, fmt.Errorf("%w: %s", ErrTransactionExists, id)
		}
		return "", false, fmt.Errorf("insert transaction: %w", MapError(err))
	}

	entriesSQL, args := insertEntriesQuery(insertedID, entries)
	if _, err := tx.ExecContext(ctx, entriesSQL, args...); err != nil {
		return "", false, fmt.Errorf("insert entries: %w", MapError(err))
	}

	for _, delta := range aggregateByAccount(entries) {
		if _, err := tx.ExecContext(ctx, queryApplyBalanceDelta, delta.Account, currency, delta.Amount); err != nil {
			return "", false, fmt.Errorf("update balance for %s: %w", delta.Account, MapError(err))
		}
	}

	if emitOutbox {
		// Same transaction as the entries and balances: the event
		// exists if and only if the posting commits. A duplicate
		// retry returned earlier and enqueues nothing.
		ev, err := outbox.NewTransactionPosted(insertedID, currency, entries, createdAt)
		if err != nil {
			return "", false, err
		}
		if err := enqueueOutboxTx(ctx, tx, ev); err != nil {
			return "", false, err
		}
	}

	if err := tx.Commit(); err != nil {
		if IsCheckViolation(err) {
			// The deferred trigger fired. ValidatePost already checks
			// the sum, so reaching here means the two disagree — fail
			// with the domain error either way.
			return "", false, fmt.Errorf("%w (rejected by database balance guard)", ledger.ErrUnbalanced)
		}
		return "", false, fmt.Errorf("commit posting: %w", MapError(err))
	}
	return insertedID, false, nil
}

// lockAndCheckAccounts locks the touched account rows FOR UPDATE in ID
// order and verifies each exists and is in the posting's currency.
// Locking (rather than plain SELECT) serialises postings that share
// an account, which keeps the maintained-balance updates race-free
// and gives holds (Day 5) a correct place to check available
// balance: reserve/capture/release take the same account locks.
func lockAndCheckAccounts(ctx context.Context, tx *sql.Tx, currency string, entries []ledger.Entry) error {
	ids := distinctAccounts(entries)
	found, err := lockAccountRows(ctx, tx, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		accCurrency, ok := found[id]
		if !ok {
			return fmt.Errorf("%w: %s", ledger.ErrUnknownAccount, id)
		}
		if accCurrency != currency {
			return fmt.Errorf("%w: %s is %s, not %s",
				ledger.ErrCurrencyMismatch, id, accCurrency, currency)
		}
	}
	return nil
}

// lockAccountRows locks the given account rows FOR UPDATE (ids must
// already be sorted and distinct, so concurrent transactions contend
// in the same order and cannot deadlock) and returns id -> currency
// for the rows that exist.
func lockAccountRows(ctx context.Context, tx *sql.Tx, ids []string) (map[string]string, error) {
	q, args := lockAccountsQuery(ids)
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("lock accounts: %w", MapError(err))
	}
	defer rows.Close()

	found := make(map[string]string, len(ids))
	for rows.Next() {
		var id, accCurrency string
		if err := rows.Scan(&id, &accCurrency); err != nil {
			return nil, fmt.Errorf("scan locked account: %w", err)
		}
		found[id] = accCurrency
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("lock accounts: %w", MapError(err))
	}
	return found, nil
}

// checkHoldsGuard refuses a live posting that would spend funds an
// active hold has reserved, mirroring the in-memory ledger: accounts
// with no active holds keep the original semantics (direct postings
// may overdraw, e.g. external funding accounts). Caller must hold
// the account row locks, which serialise this against reserve and
// capture. Journal import skips the guard: it replays history in
// journal order, where the guard already ran live, and re-importing
// an old debit must stay a duplicate no-op even if a newer hold is
// now active.
func checkHoldsGuard(ctx context.Context, tx *sql.Tx, entries []ledger.Entry, now time.Time) error {
	for _, delta := range aggregateByAccount(entries) {
		if delta.Amount >= 0 {
			continue
		}
		var held int64
		if err := tx.QueryRowContext(ctx, queryHeldSum, delta.Account, now).Scan(&held); err != nil {
			return fmt.Errorf("held sum for %s: %w", delta.Account, MapError(err))
		}
		if held == 0 {
			continue
		}
		var posted int64
		if err := tx.QueryRowContext(ctx, queryBalance, delta.Account).Scan(&posted); err != nil {
			return fmt.Errorf("balance for %s: %w", delta.Account, MapError(err))
		}
		if posted+delta.Amount < held {
			return fmt.Errorf(
				"%w: posting would spend funds reserved by active holds on %s",
				ledger.ErrInsufficientAvailable, delta.Account)
		}
	}
	return nil
}

// newTransactionID returns an opaque random ID ("tx_" + 128 bits of
// hex). Random rather than sequential: postings are concurrent and
// multi-instance once Postgres is the store, and a sequence would
// need coordination the ID does not otherwise require. Journal-era
// sequential IDs are preserved on import via PostImported.
func newTransactionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate transaction id: %w", err)
	}
	return "tx_" + hex.EncodeToString(b[:]), nil
}
