package pgstore

// Holds / authorisations in Postgres (Day 5, ADR 0004): the same
// two-phase semantics as the in-memory ledger, with row locks doing
// the serialising the ledger's mutex does there.
//
// Lock order is the correctness argument, and it is always the same:
// account rows first (sorted by ID, the order postings already use),
// then the hold row. Reserve locks both accounts before reading
// available balance, so two concurrent reserves against one account
// cannot both see the same available funds. Capture locks both
// accounts, then the hold, then posts the balanced transaction and
// settles the hold in one database transaction — money movement and
// state transition commit together or not at all, and the outbox
// events (hold_* plus transaction_posted for capture) ride in the
// same transaction.
//
// Expiry is lazy plus sweep, as in the ledger: available-balance
// queries exclude due holds whether or not they have been
// materialised yet, operations touching a due hold settle it as
// expired (with its outbox event), and ExpireHolds sweeps the rest.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
	"github.com/bashmohandes-ahmed/payledger/internal/outbox"
)

const holdColumns = `id, account_id, destination_id, amount_minor,
	captured_amount_minor, currency, state, idempotency_key,
	capture_idempotency_key, capture_transaction_id,
	created_at, expires_at, settled_at`

const (
	// Insert-or-duplicate for reserve, same pattern as transactions:
	// a retried key inserts nothing and the caller reads the
	// original hold back.
	queryInsertHold = `
		INSERT INTO holds (id, account_id, destination_id, amount_minor,
			currency, state, idempotency_key, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, 'active', $6, $7, $8)
		ON CONFLICT (idempotency_key) DO NOTHING
		RETURNING ` + holdColumns

	queryHoldByID = `SELECT ` + holdColumns + ` FROM holds WHERE id = $1`

	queryHoldByIDForUpdate = `SELECT ` + holdColumns + ` FROM holds WHERE id = $1 FOR UPDATE`

	queryHoldByKey = `SELECT ` + holdColumns + ` FROM holds WHERE idempotency_key = $1`

	queryHoldByCaptureKey = `SELECT ` + holdColumns + `
		FROM holds WHERE capture_idempotency_key = $1`

	// Active, unexpired reservations on one account. The expiry
	// predicate is what makes lazy expiry correct: a due hold stops
	// reserving funds at its expiry instant, before any sweep
	// materialises the state.
	queryHeldSum = `
		SELECT COALESCE(SUM(amount_minor), 0) FROM holds
		WHERE account_id = $1 AND state = 'active'
		  AND (expires_at IS NULL OR expires_at > $2)`

	// Posted / held in one round trip; no row means unknown account.
	queryBalances = `
		SELECT a.currency, COALESCE(b.balance_minor, 0),
			COALESCE((SELECT SUM(h.amount_minor) FROM holds h
				WHERE h.account_id = a.id AND h.state = 'active'
				  AND (h.expires_at IS NULL OR h.expires_at > $2)), 0)
		FROM accounts a
		LEFT JOIN account_balances b ON b.account_id = a.id
		WHERE a.id = $1`

	// State-guarded settle: only an active hold can transition, so a
	// race that settled it first yields no row instead of a second
	// settlement.
	queryCaptureHold = `
		UPDATE holds
		SET state = 'captured', captured_amount_minor = $2,
			capture_idempotency_key = $3, capture_transaction_id = $4,
			settled_at = $5
		WHERE id = $1 AND state = 'active'
		RETURNING ` + holdColumns

	querySettleHold = `
		UPDATE holds SET state = $2, settled_at = $3
		WHERE id = $1 AND state = 'active'
		RETURNING ` + holdColumns

	// The sweep. One statement settles every due hold; RETURNING
	// gives the rows so their hold_expired events enqueue in the
	// same transaction.
	queryExpireHolds = `
		UPDATE holds SET state = 'expired', settled_at = $1
		WHERE state = 'active' AND expires_at IS NOT NULL AND expires_at <= $1
		RETURNING ` + holdColumns
)

// ReserveHold earmarks funds on the source account (phase one). A
// retry with the same idempotency key returns the original hold
// with duplicate=true. Available balance is checked under the
// account row locks; the hold_reserved outbox event enqueues in the
// same transaction.
func (s *Store) ReserveHold(ctx context.Context, req ledger.ReserveHoldRequest) (ledger.Hold, bool, error) {
	now := time.Now().UTC()
	if err := ValidateReserveHold(req, now); err != nil {
		return ledger.Hold{}, false, err
	}
	// Idempotent retry fast path, before taking locks: the original
	// hold is the answer whatever its state now.
	if existing, err := s.holdByKey(ctx, req.IdempotencyKey); err == nil {
		h, err := s.expireHoldIfDue(ctx, existing, now)
		return h, true, err
	} else if !errors.Is(err, ledger.ErrUnknownHold) {
		return ledger.Hold{}, false, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ledger.Hold{}, false, fmt.Errorf("begin reserve hold: %w", MapError(err))
	}
	defer func() { _ = tx.Rollback() }()

	currency, err := lockHoldAccounts(ctx, tx, req.AccountID, req.DestinationID)
	if err != nil {
		return ledger.Hold{}, false, err
	}
	// Re-check the key under the account locks: a concurrent reserve
	// with the same key against these accounts has now either
	// committed (visible here) or is still waiting on the locks.
	if existing, err := scanHold(tx.QueryRowContext(ctx, queryHoldByKey, req.IdempotencyKey)); err == nil {
		return existing, true, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return ledger.Hold{}, false, fmt.Errorf("read hold by key: %w", MapError(err))
	}

	var posted, held int64
	if err := tx.QueryRowContext(ctx, queryBalance, req.AccountID).Scan(&posted); err != nil {
		return ledger.Hold{}, false, fmt.Errorf("balance for %s: %w", req.AccountID, MapError(err))
	}
	if err := tx.QueryRowContext(ctx, queryHeldSum, req.AccountID, now).Scan(&held); err != nil {
		return ledger.Hold{}, false, fmt.Errorf("held sum for %s: %w", req.AccountID, MapError(err))
	}
	if available := posted - held; req.Amount > available {
		return ledger.Hold{}, false, fmt.Errorf("%w: %s has %d available, hold needs %d",
			ledger.ErrInsufficientAvailable, req.AccountID, available, req.Amount)
	}

	id, err := newHoldID()
	if err != nil {
		return ledger.Hold{}, false, err
	}
	h, err := scanHold(tx.QueryRowContext(ctx, queryInsertHold,
		id, req.AccountID, req.DestinationID, req.Amount, currency,
		req.IdempotencyKey, now, req.ExpiresAt))
	if errors.Is(err, sql.ErrNoRows) {
		// Same key reserved concurrently against different accounts
		// (so the account locks did not serialise us): the UNIQUE
		// constraint arbitrated; return the winner.
		existing, err := scanHold(tx.QueryRowContext(ctx, queryHoldByKey, req.IdempotencyKey))
		if err != nil {
			return ledger.Hold{}, false, fmt.Errorf("read duplicate hold: %w", MapError(err))
		}
		return existing, true, nil
	}
	if err != nil {
		return ledger.Hold{}, false, fmt.Errorf("insert hold: %w", MapError(err))
	}
	ev, err := outbox.NewHoldReserved(h, now)
	if err != nil {
		return ledger.Hold{}, false, err
	}
	if err := enqueueOutboxTx(ctx, tx, ev); err != nil {
		return ledger.Hold{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return ledger.Hold{}, false, fmt.Errorf("commit reserve hold: %w", MapError(err))
	}
	return h, false, nil
}

// CaptureHold settles an active hold (phase two): posts the balanced
// source -> destination transaction, settles the hold and enqueues
// transaction_posted + hold_captured, all in one database
// transaction. amount == 0 captures in full; a partial capture
// releases the remainder. Same capture key retries return the
// original transaction with duplicate=true.
func (s *Store) CaptureHold(ctx context.Context, holdID, captureKey string, amount int64) (ledger.Hold, string, bool, error) {
	if err := ValidateCaptureHold(holdID, captureKey, amount); err != nil {
		return ledger.Hold{}, "", false, err
	}
	return s.captureHold(ctx, holdID, captureKey, amount, "", time.Now().UTC(), true)
}

// captureHold is CaptureHold plus the journal-import variant
// (preserveTxID set, emitOutbox false): imported captures keep the
// transaction ID and timestamp the journal acknowledged and announce
// nothing, exactly like PostImported.
func (s *Store) captureHold(ctx context.Context, holdID, captureKey string, amount int64, preserveTxID string, now time.Time, emitOutbox bool) (ledger.Hold, string, bool, error) {
	// Plain read first to learn which accounts to lock; the
	// authoritative read is the FOR UPDATE one inside the tx.
	peek, err := s.GetHoldRaw(ctx, holdID)
	if err != nil {
		return ledger.Hold{}, "", false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ledger.Hold{}, "", false, fmt.Errorf("begin capture hold: %w", MapError(err))
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := lockHoldAccounts(ctx, tx, peek.AccountID, peek.DestinationID); err != nil {
		return ledger.Hold{}, "", false, err
	}
	h, err := scanHold(tx.QueryRowContext(ctx, queryHoldByIDForUpdate, holdID))
	if errors.Is(err, sql.ErrNoRows) {
		return ledger.Hold{}, "", false, fmt.Errorf("%w: %s", ledger.ErrUnknownHold, holdID)
	}
	if err != nil {
		return ledger.Hold{}, "", false, fmt.Errorf("lock hold %s: %w", holdID, MapError(err))
	}
	if h.State == ledger.HoldCaptured && h.CaptureKey == captureKey {
		return h, h.CaptureTxID, true, nil
	}
	if other, err := scanHold(tx.QueryRowContext(ctx, queryHoldByCaptureKey, captureKey)); err == nil {
		if other.ID != holdID {
			return ledger.Hold{}, "", false, fmt.Errorf("%w: %s", ledger.ErrCaptureKeyReused, other.ID)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return ledger.Hold{}, "", false, fmt.Errorf("read capture key: %w", MapError(err))
	}
	if h.State != ledger.HoldActive {
		return h, "", false, fmt.Errorf("%w: %s is %s", ledger.ErrHoldNotActive, holdID, h.State)
	}
	if holdDue(h, now) {
		expired, err := s.settleHoldTx(ctx, tx, h, ledger.HoldExpired, now, emitOutbox)
		if err != nil {
			return ledger.Hold{}, "", false, err
		}
		if err := tx.Commit(); err != nil {
			return ledger.Hold{}, "", false, fmt.Errorf("commit hold expiry: %w", MapError(err))
		}
		return expired, "", false, fmt.Errorf("%w: %s is %s", ledger.ErrHoldNotActive, holdID, ledger.HoldExpired)
	}
	if amount == 0 {
		amount = h.Amount
	}
	if amount > h.Amount {
		return ledger.Hold{}, "", false, fmt.Errorf("%w: hold %s reserved %d, capture asked %d",
			ledger.ErrCaptureExceedsHold, holdID, h.Amount, amount)
	}

	txID := preserveTxID
	if txID == "" {
		if txID, err = newTransactionID(); err != nil {
			return ledger.Hold{}, "", false, err
		}
	}
	entries := []ledger.Entry{
		{Account: h.AccountID, Amount: -amount},
		{Account: h.DestinationID, Amount: amount},
	}
	var insertedID string
	err = tx.QueryRowContext(ctx, queryInsertTransaction,
		txID, ledger.CaptureTxKey(h.ID), h.Currency, now).Scan(&insertedID)
	if errors.Is(err, sql.ErrNoRows) {
		// The capture transaction already exists (journal re-import
		// racing itself): the hold update below is state-guarded, so
		// treat as duplicate only if it is this hold's capture.
		existing, err := scanHold(tx.QueryRowContext(ctx, queryHoldByID, holdID))
		if err != nil {
			return ledger.Hold{}, "", false, fmt.Errorf("read hold after duplicate capture tx: %w", MapError(err))
		}
		if existing.State == ledger.HoldCaptured {
			return existing, existing.CaptureTxID, true, nil
		}
		return ledger.Hold{}, "", false, fmt.Errorf("capture transaction for hold %s already exists but hold is %s", holdID, existing.State)
	}
	if err != nil {
		if IsUniqueViolation(err) {
			return ledger.Hold{}, "", false, fmt.Errorf("%w: %s", ErrTransactionExists, txID)
		}
		return ledger.Hold{}, "", false, fmt.Errorf("insert capture transaction: %w", MapError(err))
	}
	entriesSQL, args := insertEntriesQuery(insertedID, entries)
	if _, err := tx.ExecContext(ctx, entriesSQL, args...); err != nil {
		return ledger.Hold{}, "", false, fmt.Errorf("insert capture entries: %w", MapError(err))
	}
	for _, delta := range aggregateByAccount(entries) {
		if _, err := tx.ExecContext(ctx, queryApplyBalanceDelta, delta.Account, h.Currency, delta.Amount); err != nil {
			return ledger.Hold{}, "", false, fmt.Errorf("update balance for %s: %w", delta.Account, MapError(err))
		}
	}
	captured, err := scanHold(tx.QueryRowContext(ctx, queryCaptureHold,
		holdID, amount, captureKey, insertedID, now))
	if err != nil {
		return ledger.Hold{}, "", false, fmt.Errorf("settle captured hold %s: %w", holdID, MapError(err))
	}
	if emitOutbox {
		posted, err := outbox.NewTransactionPosted(insertedID, h.Currency, entries, now)
		if err != nil {
			return ledger.Hold{}, "", false, err
		}
		if err := enqueueOutboxTx(ctx, tx, posted); err != nil {
			return ledger.Hold{}, "", false, err
		}
		ev, err := outbox.NewHoldCaptured(captured, now)
		if err != nil {
			return ledger.Hold{}, "", false, err
		}
		if err := enqueueOutboxTx(ctx, tx, ev); err != nil {
			return ledger.Hold{}, "", false, err
		}
	}
	if err := tx.Commit(); err != nil {
		if IsCheckViolation(err) {
			return ledger.Hold{}, "", false, fmt.Errorf("%w (rejected by database balance guard)", ledger.ErrUnbalanced)
		}
		return ledger.Hold{}, "", false, fmt.Errorf("commit capture hold: %w", MapError(err))
	}
	return captured, insertedID, false, nil
}

// ReleaseHold frees an active hold without moving money. Releasing
// an already released hold returns duplicate=true; captured/expired
// holds conflict with ErrHoldNotActive.
func (s *Store) ReleaseHold(ctx context.Context, holdID string) (ledger.Hold, bool, error) {
	if holdID == "" {
		return ledger.Hold{}, false, ledger.ErrUnknownHold
	}
	peek, err := s.GetHoldRaw(ctx, holdID)
	if err != nil {
		return ledger.Hold{}, false, err
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ledger.Hold{}, false, fmt.Errorf("begin release hold: %w", MapError(err))
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := lockAccountRows(ctx, tx, []string{peek.AccountID}); err != nil {
		return ledger.Hold{}, false, err
	}
	h, err := scanHold(tx.QueryRowContext(ctx, queryHoldByIDForUpdate, holdID))
	if errors.Is(err, sql.ErrNoRows) {
		return ledger.Hold{}, false, fmt.Errorf("%w: %s", ledger.ErrUnknownHold, holdID)
	}
	if err != nil {
		return ledger.Hold{}, false, fmt.Errorf("lock hold %s: %w", holdID, MapError(err))
	}
	if h.State == ledger.HoldReleased {
		return h, true, nil
	}
	if h.State != ledger.HoldActive {
		return h, false, fmt.Errorf("%w: %s is %s", ledger.ErrHoldNotActive, holdID, h.State)
	}
	if holdDue(h, now) {
		expired, err := s.settleHoldTx(ctx, tx, h, ledger.HoldExpired, now, true)
		if err != nil {
			return ledger.Hold{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return ledger.Hold{}, false, fmt.Errorf("commit hold expiry: %w", MapError(err))
		}
		return expired, false, fmt.Errorf("%w: %s is %s", ledger.ErrHoldNotActive, holdID, ledger.HoldExpired)
	}
	released, err := s.settleHoldTx(ctx, tx, h, ledger.HoldReleased, now, true)
	if err != nil {
		return ledger.Hold{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return ledger.Hold{}, false, fmt.Errorf("commit release hold: %w", MapError(err))
	}
	return released, false, nil
}

// GetHold returns one hold, materialising expiry first if due, so
// callers never see a dead hold reported active.
func (s *Store) GetHold(ctx context.Context, holdID string) (ledger.Hold, error) {
	h, err := s.GetHoldRaw(ctx, holdID)
	if err != nil {
		return ledger.Hold{}, err
	}
	return s.expireHoldIfDue(ctx, h, time.Now().UTC())
}

// GetHoldRaw returns the stored hold without materialising expiry.
// Internal lock-ordering reads use it; API callers want GetHold.
func (s *Store) GetHoldRaw(ctx context.Context, holdID string) (ledger.Hold, error) {
	h, err := scanHold(s.db.QueryRowContext(ctx, queryHoldByID, holdID))
	if errors.Is(err, sql.ErrNoRows) {
		return ledger.Hold{}, fmt.Errorf("%w: %s", ledger.ErrUnknownHold, holdID)
	}
	if err != nil {
		return ledger.Hold{}, fmt.Errorf("get hold %s: %w", holdID, MapError(err))
	}
	return h, nil
}

func (s *Store) holdByKey(ctx context.Context, key string) (ledger.Hold, error) {
	h, err := scanHold(s.db.QueryRowContext(ctx, queryHoldByKey, key))
	if errors.Is(err, sql.ErrNoRows) {
		return ledger.Hold{}, fmt.Errorf("%w: key %q", ledger.ErrUnknownHold, key)
	}
	if err != nil {
		return ledger.Hold{}, fmt.Errorf("get hold by key: %w", MapError(err))
	}
	return h, nil
}

// AccountBalances returns posted / held / available for one account. Held
// excludes due holds whether or not expiry has been materialised.
func (s *Store) AccountBalances(ctx context.Context, accountID string) (ledger.AccountBalances, error) {
	var b ledger.AccountBalances
	b.Account = accountID
	err := s.db.QueryRowContext(ctx, queryBalances, accountID, time.Now().UTC()).
		Scan(&b.Currency, &b.Posted, &b.Held)
	if errors.Is(err, sql.ErrNoRows) {
		return ledger.AccountBalances{}, fmt.Errorf("%w: %s", ledger.ErrUnknownAccount, accountID)
	}
	if err != nil {
		return ledger.AccountBalances{}, fmt.Errorf("balances for %s: %w", accountID, MapError(err))
	}
	b.Available = b.Posted - b.Held
	return b, nil
}

// ExpireHolds settles every due active hold as expired, enqueueing
// each hold_expired event in the same transaction, and returns how
// many settled. Lazy expiry already keeps balances correct; this is
// the operator sweep that materialises state promptly.
func (s *Store) ExpireHolds(ctx context.Context, now time.Time) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin expire holds: %w", MapError(err))
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, queryExpireHolds, now)
	if err != nil {
		return 0, fmt.Errorf("expire holds: %w", MapError(err))
	}
	var expired []ledger.Hold
	for rows.Next() {
		h, err := scanHoldRows(rows)
		if err != nil {
			_ = rows.Close()
			return 0, err
		}
		expired = append(expired, h)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("expire holds: %w", MapError(err))
	}
	_ = rows.Close()

	for _, h := range expired {
		ev, err := outbox.NewHoldExpired(h, now)
		if err != nil {
			return 0, err
		}
		if err := enqueueOutboxTx(ctx, tx, ev); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit expire holds: %w", MapError(err))
	}
	return len(expired), nil
}

// expireHoldIfDue materialises h as expired (with its outbox event)
// if it is active and due at now, under the standard lock order.
func (s *Store) expireHoldIfDue(ctx context.Context, h ledger.Hold, now time.Time) (ledger.Hold, error) {
	if !holdDue(h, now) {
		return h, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ledger.Hold{}, fmt.Errorf("begin expire hold: %w", MapError(err))
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := lockAccountRows(ctx, tx, []string{h.AccountID}); err != nil {
		return ledger.Hold{}, err
	}
	locked, err := scanHold(tx.QueryRowContext(ctx, queryHoldByIDForUpdate, h.ID))
	if err != nil {
		return ledger.Hold{}, fmt.Errorf("lock hold %s: %w", h.ID, MapError(err))
	}
	if !holdDue(locked, now) {
		return locked, nil // settled or extended meanwhile; report truth
	}
	expired, err := s.settleHoldTx(ctx, tx, locked, ledger.HoldExpired, now, true)
	if err != nil {
		return ledger.Hold{}, err
	}
	if err := tx.Commit(); err != nil {
		return ledger.Hold{}, fmt.Errorf("commit hold expiry: %w", MapError(err))
	}
	return expired, nil
}

// settleHoldTx transitions an active hold to released/expired inside
// tx and enqueues the matching event. Caller holds the account and
// hold locks and commits.
func (s *Store) settleHoldTx(ctx context.Context, tx *sql.Tx, h ledger.Hold, state ledger.HoldState, now time.Time, emitOutbox bool) (ledger.Hold, error) {
	settled, err := scanHold(tx.QueryRowContext(ctx, querySettleHold, h.ID, string(state), now))
	if err != nil {
		return ledger.Hold{}, fmt.Errorf("settle hold %s as %s: %w", h.ID, state, MapError(err))
	}
	if emitOutbox {
		var ev outbox.Event
		if state == ledger.HoldReleased {
			ev, err = outbox.NewHoldReleased(settled, now)
		} else {
			ev, err = outbox.NewHoldExpired(settled, now)
		}
		if err != nil {
			return ledger.Hold{}, err
		}
		if err := enqueueOutboxTx(ctx, tx, ev); err != nil {
			return ledger.Hold{}, err
		}
	}
	return settled, nil
}

func holdDue(h ledger.Hold, now time.Time) bool {
	return h.State == ledger.HoldActive && h.ExpiresAt != nil && !h.ExpiresAt.After(now)
}

// lockHoldAccounts locks both accounts in ID order and verifies they
// exist and share a currency, returning that currency.
func lockHoldAccounts(ctx context.Context, tx *sql.Tx, accountID, destinationID string) (string, error) {
	ids := []string{accountID, destinationID}
	sort.Strings(ids)
	found, err := lockAccountRows(ctx, tx, ids)
	if err != nil {
		return "", err
	}
	src, ok := found[accountID]
	if !ok {
		return "", fmt.Errorf("%w: %s", ledger.ErrUnknownAccount, accountID)
	}
	dst, ok := found[destinationID]
	if !ok {
		return "", fmt.Errorf("%w: %s", ledger.ErrUnknownAccount, destinationID)
	}
	if src != dst {
		return "", fmt.Errorf("%w: %s is %s, %s is %s",
			ledger.ErrCurrencyMismatch, accountID, src, destinationID, dst)
	}
	return src, nil
}

// --- journal import variants (no outbox, IDs/times preserved) ---

// ReserveHoldImported inserts a journal-era hold as active,
// preserving its ID and timestamps. No available-balance check:
// PlanImport validated the journal as a sequence, and re-import
// must converge. Duplicate (same key) reports duplicate=true.
func (s *Store) ReserveHoldImported(ctx context.Context, h ledger.Hold) (bool, error) {
	_, err := scanHold(s.db.QueryRowContext(ctx, queryInsertHold,
		h.ID, h.AccountID, h.DestinationID, h.Amount, h.Currency,
		h.IdempotencyKey, h.CreatedAt, h.ExpiresAt))
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		if IsUniqueViolation(err) {
			return false, fmt.Errorf("imported hold id %s already exists under a different key", h.ID)
		}
		return false, fmt.Errorf("import hold %s: %w", h.ID, MapError(err))
	}
	return false, nil
}

// CaptureHoldImported settles an imported hold, preserving the
// capture transaction ID and time from the journal.
func (s *Store) CaptureHoldImported(ctx context.Context, holdID, captureKey, txID string, amount int64, at time.Time) (bool, error) {
	_, _, dup, err := s.captureHold(ctx, holdID, captureKey, amount, txID, at, false)
	return dup, err
}

// SettleHoldImported applies a journal release/expiry record.
func (s *Store) SettleHoldImported(ctx context.Context, holdID string, state ledger.HoldState, at time.Time) (bool, error) {
	if state != ledger.HoldReleased && state != ledger.HoldExpired {
		return false, fmt.Errorf("imported settlement state %q is not released/expired", state)
	}
	peek, err := s.GetHoldRaw(ctx, holdID)
	if err != nil {
		return false, err
	}
	if peek.State == state {
		return true, nil
	}
	if peek.State != ledger.HoldActive {
		return false, fmt.Errorf("%w: %s is %s", ledger.ErrHoldNotActive, holdID, peek.State)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin settle imported hold: %w", MapError(err))
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := lockAccountRows(ctx, tx, []string{peek.AccountID}); err != nil {
		return false, err
	}
	locked, err := scanHold(tx.QueryRowContext(ctx, queryHoldByIDForUpdate, holdID))
	if err != nil {
		return false, fmt.Errorf("lock hold %s: %w", holdID, MapError(err))
	}
	if locked.State == state {
		return true, nil
	}
	if locked.State != ledger.HoldActive {
		return false, fmt.Errorf("%w: %s is %s", ledger.ErrHoldNotActive, holdID, locked.State)
	}
	if _, err := s.settleHoldTx(ctx, tx, locked, state, at, false); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit settle imported hold: %w", MapError(err))
	}
	return false, nil
}

// newHoldID returns "hold_" + 128 bits of hex, like transaction IDs:
// unique without coordination between instances.
func newHoldID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate hold id: %w", err)
	}
	return "hold_" + hex.EncodeToString(b[:]), nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanHold(row rowScanner) (ledger.Hold, error) {
	var (
		h           ledger.Hold
		state       string
		captureKey  sql.NullString
		captureTxID sql.NullString
		expiresAt   sql.NullTime
		settledAt   sql.NullTime
	)
	err := row.Scan(&h.ID, &h.AccountID, &h.DestinationID, &h.Amount,
		&h.CapturedAmount, &h.Currency, &state, &h.IdempotencyKey,
		&captureKey, &captureTxID, &h.CreatedAt, &expiresAt, &settledAt)
	if err != nil {
		return ledger.Hold{}, err
	}
	h.State = ledger.HoldState(state)
	h.CaptureKey = captureKey.String
	h.CaptureTxID = captureTxID.String
	h.ExpiresAt = nullTimePtr(expiresAt)
	h.SettledAt = nullTimePtr(settledAt)
	return h, nil
}

func scanHoldRows(rows *sql.Rows) (ledger.Hold, error) {
	h, err := scanHold(rows)
	if err != nil {
		return ledger.Hold{}, fmt.Errorf("scan expired hold: %w", err)
	}
	return h, nil
}
