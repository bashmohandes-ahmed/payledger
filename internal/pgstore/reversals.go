package pgstore

// Refunds and reversals in Postgres (Day 6, ADR 0005): the same
// semantics as the in-memory ledger, with row locks doing the
// serialising the ledger's mutex does there.
//
// Lock order is the correctness argument, and it matches holds:
// account rows first (sorted by ID, the order postings already
// use), then the original transaction row FOR UPDATE. Two
// concurrent refunds of one original therefore serialise before
// either reads the cumulative refunded total, so together they can
// never pass the cap; a refund racing a posting or a hold capture
// on the same accounts serialises on the account rows. The
// migration's trigger re-checks the cap at INSERT as defence in
// depth against writers that skip this code.
//
// A refund commits atomically: reversing transaction, its entries,
// maintained balances, the reversal link row and both outbox
// events (transaction_posted for the money movement,
// transaction_reversed for the link) — all or none.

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

const reversalColumns = `id, original_transaction_id, transaction_id,
	amount_minor, currency, reason, idempotency_key, full_remaining,
	created_at`

const (
	// Insert-or-duplicate for the reversal link, same pattern as
	// transactions and holds: a retried key inserts nothing and the
	// caller reads the original reversal back (and rolls its own
	// transaction back, discarding any entries it staged).
	queryInsertReversal = `
		INSERT INTO reversals (id, original_transaction_id, transaction_id,
			amount_minor, currency, reason, idempotency_key,
			full_remaining, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (idempotency_key) DO NOTHING
		RETURNING ` + reversalColumns

	queryReversalByID = `SELECT ` + reversalColumns + ` FROM reversals WHERE id = $1`

	queryReversalByKey = `SELECT ` + reversalColumns + ` FROM reversals WHERE idempotency_key = $1`

	// Is this transaction itself a reversing transaction? One row
	// here means it cannot be reversed (ADR 0005).
	queryReversalByTransactionID = `SELECT ` + reversalColumns + `
		FROM reversals WHERE transaction_id = $1`

	// Every refund against one original, oldest first.
	queryReversalsForOriginal = `SELECT ` + reversalColumns + `
		FROM reversals WHERE original_transaction_id = $1
		ORDER BY created_at, id`

	// The cumulative refunded total the cap is checked against.
	// Read under the original transaction row lock (see
	// queryLockTransaction), so concurrent refunds cannot both
	// read the same pre-refund total and both fit.
	queryRefundedSum = `
		SELECT COALESCE(SUM(amount_minor), 0) FROM reversals
		WHERE original_transaction_id = $1`

	queryTransactionByID = `
		SELECT id, idempotency_key, currency, created_at
		FROM transactions WHERE id = $1`

	// The original row lock, taken after the account locks — the
	// same order holds take their hold row in.
	queryLockTransaction = `
		SELECT id, idempotency_key, currency, created_at
		FROM transactions WHERE id = $1 FOR UPDATE`

	// A transaction's entries in posted order (position preserves
	// the order the client submitted them in).
	queryTransactionEntries = `
		SELECT account_id, amount_minor FROM entries
		WHERE transaction_id = $1 ORDER BY position`
)

// ReverseTransaction refunds all or part of a posted transaction as
// a new reversing transaction linked to the original. Amount 0 in
// the request refunds everything that remains. A retry with the
// same key and parameters returns the original reversal with
// duplicate=true; the same key with different parameters is
// ledger.ErrReversalKeyReused. Semantics match the journal ledger
// exactly (see internal/ledger/reversals.go).
func (s *Store) ReverseTransaction(ctx context.Context, req ledger.ReverseTransactionRequest) (ledger.ReversalView, bool, error) {
	if err := ValidateReverseTransaction(req); err != nil {
		return ledger.ReversalView{}, false, err
	}
	return s.reverse(ctx, req, reversalOptions{at: time.Now().UTC(), emitOutbox: true})
}

// ReverseTransactionImported is ReverseTransaction for journal
// import: the reversal ID, reversing transaction ID and timestamp
// the journal acknowledged are preserved, no outbox events are
// emitted (imported history is not re-announced), and the
// held-funds guard is skipped — PlanImport validated the journal as
// a sequence where the guard already ran live, and re-importing an
// old refund must stay a duplicate no-op even if a newer hold is
// now active. The reversing entries recomputed from the original
// must match the journal's, or the import refuses rather than
// silently rewriting history.
func (s *Store) ReverseTransactionImported(ctx context.Context, r ledger.Reversal) (bool, error) {
	req := ledger.ReverseTransactionRequest{
		IdempotencyKey:        r.IdempotencyKey,
		OriginalTransactionID: r.OriginalTransactionID,
		Amount:                r.Amount,
		Reason:                r.Reason,
	}
	if r.FullRemaining {
		req.Amount = 0 // match the request as the client made it
	}
	_, dup, err := s.reverse(ctx, req, reversalOptions{
		preserveReversalID: r.ID,
		preserveTxID:       r.TransactionID,
		at:                 r.CreatedAt,
		emitOutbox:         false,
		expectedAmount:     r.Amount,
		expectedEntries:    r.Entries,
	})
	return dup, err
}

type reversalOptions struct {
	preserveReversalID string
	preserveTxID       string
	at                 time.Time
	emitOutbox         bool
	// expectedAmount/expectedEntries pin journal import to the
	// history it is importing; zero/nil on the live path.
	expectedAmount  int64
	expectedEntries []ledger.Entry
}

func (s *Store) reverse(ctx context.Context, req ledger.ReverseTransactionRequest, opts reversalOptions) (ledger.ReversalView, bool, error) {
	if err := ValidateReverseTransaction(req); err != nil {
		return ledger.ReversalView{}, false, err
	}
	// Idempotent retry fast path, before taking locks: the recorded
	// reversal is the answer if this is the same request, and a
	// conflict if the key was reused for a different one.
	if existing, err := s.reversalByKey(ctx, req.IdempotencyKey); err == nil {
		if err := checkSameReversal(existing, req, opts); err != nil {
			return ledger.ReversalView{}, false, err
		}
		view, err := s.reversalView(ctx, s.db, existing)
		return view, true, err
	} else if !errors.Is(err, ledger.ErrUnknownReversal) {
		return ledger.ReversalView{}, false, err
	}

	// Plain reads first to learn which accounts to lock; entries are
	// append-only, so the account set cannot change under us. The
	// authoritative reads happen inside the transaction, under lock.
	original, err := s.transactionByID(ctx, s.db, req.OriginalTransactionID)
	if err != nil {
		return ledger.ReversalView{}, false, err
	}
	originalEntries, err := entriesForTx(ctx, s.db, original.ID)
	if err != nil {
		return ledger.ReversalView{}, false, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ledger.ReversalView{}, false, fmt.Errorf("begin reversal: %w", MapError(err))
	}
	defer func() { _ = tx.Rollback() }()

	if err := lockAndCheckAccounts(ctx, tx, original.Currency, originalEntries); err != nil {
		return ledger.ReversalView{}, false, err
	}
	locked, err := scanTransaction(tx.QueryRowContext(ctx, queryLockTransaction, original.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return ledger.ReversalView{}, false, fmt.Errorf("%w: %s", ledger.ErrUnknownTransaction, original.ID)
	}
	if err != nil {
		return ledger.ReversalView{}, false, fmt.Errorf("lock original transaction %s: %w", original.ID, MapError(err))
	}
	original = locked

	// Re-check the key under the locks: a concurrent refund with the
	// same key against this original has now either committed
	// (visible here) or is still waiting on the locks.
	if existing, err := scanReversal(tx.QueryRowContext(ctx, queryReversalByKey, req.IdempotencyKey)); err == nil {
		if err := checkSameReversal(existing, req, opts); err != nil {
			return ledger.ReversalView{}, false, err
		}
		view, err := s.reversalView(ctx, tx, existing)
		return view, true, err
	} else if !errors.Is(err, sql.ErrNoRows) {
		return ledger.ReversalView{}, false, fmt.Errorf("read reversal by key: %w", MapError(err))
	}
	if _, err := scanReversal(tx.QueryRowContext(ctx, queryReversalByTransactionID, original.ID)); err == nil {
		return ledger.ReversalView{}, false, fmt.Errorf("%w: %s", ledger.ErrCannotReverseReversal, original.ID)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return ledger.ReversalView{}, false, fmt.Errorf("check original is not a reversal: %w", MapError(err))
	}

	var refundedBefore int64
	if err := tx.QueryRowContext(ctx, queryRefundedSum, original.ID).Scan(&refundedBefore); err != nil {
		return ledger.ReversalView{}, false, fmt.Errorf("refunded total for %s: %w", original.ID, MapError(err))
	}
	amount := req.Amount
	if amount == 0 {
		amount = ledger.RefundableAmount(originalEntries) - refundedBefore
		if amount <= 0 {
			return ledger.ReversalView{}, false, fmt.Errorf(
				"%w: %s is already fully refunded", ledger.ErrRefundExceedsOriginal, original.ID)
		}
	}
	if opts.expectedAmount > 0 && amount != opts.expectedAmount {
		return ledger.ReversalView{}, false, fmt.Errorf(
			"imported reversal of %s resolves to %d, journal recorded %d",
			original.ID, amount, opts.expectedAmount)
	}
	entries, originalAmount, err := ledger.ReversalEntriesFor(originalEntries, amount, refundedBefore)
	if err != nil {
		return ledger.ReversalView{}, false, err
	}
	if opts.expectedEntries != nil && !entriesEqual(entries, opts.expectedEntries) {
		return ledger.ReversalView{}, false, fmt.Errorf(
			"imported reversal entries for %s do not match the journal", original.ID)
	}
	if opts.emitOutbox {
		// Held-funds guard, same rule as a direct posting: the
		// refund debits the original payee(s) and may not spend
		// reserved funds. Journal import skips it (see
		// ReverseTransactionImported).
		if err := checkHoldsGuard(ctx, tx, entries, opts.at); err != nil {
			return ledger.ReversalView{}, false, err
		}
	}

	reversalID := opts.preserveReversalID
	if reversalID == "" {
		if reversalID, err = newReversalID(); err != nil {
			return ledger.ReversalView{}, false, err
		}
	}
	txID := opts.preserveTxID
	if txID == "" {
		if txID, err = newTransactionID(); err != nil {
			return ledger.ReversalView{}, false, err
		}
	}
	var insertedTxID string
	err = tx.QueryRowContext(ctx, queryInsertTransaction,
		txID, ledger.ReversalTxKey(req.IdempotencyKey), original.Currency, opts.at).Scan(&insertedTxID)
	if errors.Is(err, sql.ErrNoRows) {
		// The namespaced transaction key is taken: either a
		// concurrent refund with this client key committed first
		// (return it as the duplicate), or a posting squatted in
		// the reversal namespace (a key conflict). Nothing is
		// committed either way; the deferred rollback discards
		// this transaction.
		existing, err := scanReversal(tx.QueryRowContext(ctx, queryReversalByKey, req.IdempotencyKey))
		if errors.Is(err, sql.ErrNoRows) {
			return ledger.ReversalView{}, false, fmt.Errorf(
				"%w: key namespace collision", ledger.ErrReversalKeyReused)
		}
		if err != nil {
			return ledger.ReversalView{}, false, fmt.Errorf("read reversal after duplicate transaction: %w", MapError(err))
		}
		if err := checkSameReversal(existing, req, opts); err != nil {
			return ledger.ReversalView{}, false, err
		}
		view, err := s.reversalView(ctx, tx, existing)
		return view, true, err
	}
	if err != nil {
		if IsUniqueViolation(err) {
			return ledger.ReversalView{}, false, fmt.Errorf("%w: %s", ErrTransactionExists, txID)
		}
		return ledger.ReversalView{}, false, fmt.Errorf("insert reversing transaction: %w", MapError(err))
	}

	entriesSQL, args := insertEntriesQuery(insertedTxID, entries)
	if _, err := tx.ExecContext(ctx, entriesSQL, args...); err != nil {
		return ledger.ReversalView{}, false, fmt.Errorf("insert reversal entries: %w", MapError(err))
	}
	for _, delta := range aggregateByAccount(entries) {
		if _, err := tx.ExecContext(ctx, queryApplyBalanceDelta, delta.Account, original.Currency, delta.Amount); err != nil {
			return ledger.ReversalView{}, false, fmt.Errorf("update balance for %s: %w", delta.Account, MapError(err))
		}
	}

	r := ledger.Reversal{
		ID:                    reversalID,
		OriginalTransactionID: original.ID,
		TransactionID:         insertedTxID,
		Amount:                amount,
		Currency:              original.Currency,
		Reason:                req.Reason,
		IdempotencyKey:        req.IdempotencyKey,
		FullRemaining:         req.Amount == 0,
		Entries:               entries,
		CreatedAt:             opts.at,
	}
	inserted, err := scanReversal(tx.QueryRowContext(ctx, queryInsertReversal,
		r.ID, r.OriginalTransactionID, r.TransactionID, r.Amount,
		r.Currency, r.Reason, r.IdempotencyKey, r.FullRemaining, r.CreatedAt))
	if errors.Is(err, sql.ErrNoRows) {
		// A concurrent refund with this key won the link row (its
		// reversing transaction used a different key slot, e.g. a
		// journal import racing a live refund). Return the winner
		// without committing: the deferred rollback undoes the
		// entries and balances staged above.
		existing, err := scanReversal(tx.QueryRowContext(ctx, queryReversalByKey, req.IdempotencyKey))
		if err != nil {
			return ledger.ReversalView{}, false, fmt.Errorf("read duplicate reversal: %w", MapError(err))
		}
		if err := checkSameReversal(existing, req, opts); err != nil {
			return ledger.ReversalView{}, false, err
		}
		view, err := s.reversalView(ctx, tx, existing)
		return view, true, err
	}
	if err != nil {
		if IsCheckViolation(err) {
			// The cap trigger fired. The checks above ran under the
			// original row lock, so reaching here means a writer
			// outside this code moved the total — fail with the
			// domain error either way.
			return ledger.ReversalView{}, false, fmt.Errorf(
				"%w (rejected by database reversal guard)", ledger.ErrRefundExceedsOriginal)
		}
		if IsUniqueViolation(err) {
			return ledger.ReversalView{}, false, fmt.Errorf(
				"%w: reversal id %s already exists", ledger.ErrReversalKeyReused, reversalID)
		}
		return ledger.ReversalView{}, false, fmt.Errorf("insert reversal: %w", MapError(err))
	}
	r.CreatedAt = inserted.CreatedAt

	view := ledger.ReversalView{
		Reversal:            r,
		OriginalAmount:      originalAmount,
		RefundedAmount:      refundedBefore + amount,
		RemainingRefundable: originalAmount - refundedBefore - amount,
	}
	if opts.emitOutbox {
		// Same transaction as the entries and balances: both events
		// exist if and only if the refund commits. Consumers
		// rebuilding balances need transaction_posted; consumers
		// tracking refunds need the link in transaction_reversed.
		posted, err := outbox.NewTransactionPosted(insertedTxID, original.Currency, entries, opts.at)
		if err != nil {
			return ledger.ReversalView{}, false, err
		}
		if err := enqueueOutboxTx(ctx, tx, posted); err != nil {
			return ledger.ReversalView{}, false, err
		}
		ev, err := outbox.NewTransactionReversed(view, opts.at)
		if err != nil {
			return ledger.ReversalView{}, false, err
		}
		if err := enqueueOutboxTx(ctx, tx, ev); err != nil {
			return ledger.ReversalView{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		if IsCheckViolation(err) {
			return ledger.ReversalView{}, false, fmt.Errorf(
				"%w (rejected by database balance guard)", ledger.ErrUnbalanced)
		}
		return ledger.ReversalView{}, false, fmt.Errorf("commit reversal: %w", MapError(err))
	}
	return view, false, nil
}

// checkSameReversal is the idempotent-retry test plus, for journal
// import, identity: a re-imported reversal must be the same
// reversal (same preserved IDs), not merely an equivalent one
// under the same key.
func checkSameReversal(existing ledger.Reversal, req ledger.ReverseTransactionRequest, opts reversalOptions) error {
	if !ledger.SameReversalRequest(existing, req) {
		return fmt.Errorf("%w: %s", ledger.ErrReversalKeyReused, existing.ID)
	}
	if opts.preserveReversalID != "" && existing.ID != opts.preserveReversalID {
		return fmt.Errorf("%w: key already identifies reversal %s, journal has %s",
			ledger.ErrReversalKeyReused, existing.ID, opts.preserveReversalID)
	}
	if opts.preserveTxID != "" && existing.TransactionID != opts.preserveTxID {
		return fmt.Errorf("%w: key already identifies reversing transaction %s, journal has %s",
			ledger.ErrReversalKeyReused, existing.TransactionID, opts.preserveTxID)
	}
	return nil
}

// GetReversal returns one reversal with the original's current
// refund position.
func (s *Store) GetReversal(ctx context.Context, reversalID string) (ledger.ReversalView, error) {
	r, err := scanReversal(s.db.QueryRowContext(ctx, queryReversalByID, reversalID))
	if errors.Is(err, sql.ErrNoRows) {
		return ledger.ReversalView{}, fmt.Errorf("%w: %s", ledger.ErrUnknownReversal, reversalID)
	}
	if err != nil {
		return ledger.ReversalView{}, fmt.Errorf("get reversal %s: %w", reversalID, MapError(err))
	}
	return s.reversalView(ctx, s.db, r)
}

func (s *Store) reversalByKey(ctx context.Context, key string) (ledger.Reversal, error) {
	r, err := scanReversal(s.db.QueryRowContext(ctx, queryReversalByKey, key))
	if errors.Is(err, sql.ErrNoRows) {
		return ledger.Reversal{}, fmt.Errorf("%w: key %q", ledger.ErrUnknownReversal, key)
	}
	if err != nil {
		return ledger.Reversal{}, fmt.Errorf("get reversal by key: %w", MapError(err))
	}
	return r, nil
}

// GetTransaction returns one transaction with its refund position
// and, where relevant, its reversal link or the refunds against it.
func (s *Store) GetTransaction(ctx context.Context, txID string) (ledger.TransactionView, error) {
	tx, err := s.transactionByID(ctx, s.db, txID)
	if err != nil {
		return ledger.TransactionView{}, err
	}
	entries, err := entriesForTx(ctx, s.db, txID)
	if err != nil {
		return ledger.TransactionView{}, err
	}
	tx.Entries = entries
	originalAmount := ledger.RefundableAmount(entries)
	var refunded int64
	if err := s.db.QueryRowContext(ctx, queryRefundedSum, txID).Scan(&refunded); err != nil {
		return ledger.TransactionView{}, fmt.Errorf("refunded total for %s: %w", txID, MapError(err))
	}
	view := ledger.TransactionView{
		Transaction:         tx,
		OriginalAmount:      originalAmount,
		RefundedAmount:      refunded,
		RemainingRefundable: originalAmount - refunded,
	}
	if r, err := scanReversal(s.db.QueryRowContext(ctx, queryReversalByTransactionID, txID)); err == nil {
		if r.Entries, err = entriesForTx(ctx, s.db, r.TransactionID); err != nil {
			return ledger.TransactionView{}, err
		}
		view.Reversal = &r
	} else if !errors.Is(err, sql.ErrNoRows) {
		return ledger.TransactionView{}, fmt.Errorf("read reversal link for %s: %w", txID, MapError(err))
	}
	rows, err := s.db.QueryContext(ctx, queryReversalsForOriginal, txID)
	if err != nil {
		return ledger.TransactionView{}, fmt.Errorf("list reversals for %s: %w", txID, MapError(err))
	}
	var refunds []ledger.Reversal
	for rows.Next() {
		r, err := scanReversal(rows)
		if err != nil {
			_ = rows.Close()
			return ledger.TransactionView{}, fmt.Errorf("scan reversal for %s: %w", txID, err)
		}
		refunds = append(refunds, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return ledger.TransactionView{}, fmt.Errorf("list reversals for %s: %w", txID, MapError(err))
	}
	_ = rows.Close()
	for i := range refunds {
		if refunds[i].Entries, err = entriesForTx(ctx, s.db, refunds[i].TransactionID); err != nil {
			return ledger.TransactionView{}, err
		}
	}
	view.Reversals = refunds
	return view, nil
}

// reversalView assembles the read-time refund position around a
// stored reversal, fetching its entries and the original's totals
// through q (the pool, or the caller's transaction when the view
// must reflect uncommitted-but-locked state).
func (s *Store) reversalView(ctx context.Context, q rowQuerier, r ledger.Reversal) (ledger.ReversalView, error) {
	if len(r.Entries) == 0 {
		entries, err := entriesForTx(ctx, q, r.TransactionID)
		if err != nil {
			return ledger.ReversalView{}, err
		}
		r.Entries = entries
	}
	originalEntries, err := entriesForTx(ctx, q, r.OriginalTransactionID)
	if err != nil {
		return ledger.ReversalView{}, err
	}
	originalAmount := ledger.RefundableAmount(originalEntries)
	var refunded int64
	if err := q.QueryRowContext(ctx, queryRefundedSum, r.OriginalTransactionID).Scan(&refunded); err != nil {
		return ledger.ReversalView{}, fmt.Errorf("refunded total for %s: %w", r.OriginalTransactionID, MapError(err))
	}
	return ledger.ReversalView{
		Reversal:            r,
		OriginalAmount:      originalAmount,
		RefundedAmount:      refunded,
		RemainingRefundable: originalAmount - refunded,
	}, nil
}

// rowQuerier is satisfied by *sql.DB and *sql.Tx, so read helpers
// work both on the pool and inside a caller's transaction.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (s *Store) transactionByID(ctx context.Context, q rowQuerier, txID string) (ledger.Transaction, error) {
	tx, err := scanTransaction(q.QueryRowContext(ctx, queryTransactionByID, txID))
	if errors.Is(err, sql.ErrNoRows) {
		return ledger.Transaction{}, fmt.Errorf("%w: %s", ledger.ErrUnknownTransaction, txID)
	}
	if err != nil {
		return ledger.Transaction{}, fmt.Errorf("get transaction %s: %w", txID, MapError(err))
	}
	return tx, nil
}

func entriesForTx(ctx context.Context, q rowQuerier, txID string) ([]ledger.Entry, error) {
	rows, err := q.QueryContext(ctx, queryTransactionEntries, txID)
	if err != nil {
		return nil, fmt.Errorf("entries for %s: %w", txID, MapError(err))
	}
	defer rows.Close()
	var entries []ledger.Entry
	for rows.Next() {
		var e ledger.Entry
		if err := rows.Scan(&e.Account, &e.Amount); err != nil {
			return nil, fmt.Errorf("scan entry for %s: %w", txID, err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("entries for %s: %w", txID, MapError(err))
	}
	return entries, nil
}

func scanTransaction(row rowScanner) (ledger.Transaction, error) {
	var tx ledger.Transaction
	err := row.Scan(&tx.ID, &tx.IdempotencyKey, &tx.Currency, &tx.CreatedAt)
	if err != nil {
		return ledger.Transaction{}, err
	}
	return tx, nil
}

func scanReversal(row rowScanner) (ledger.Reversal, error) {
	var r ledger.Reversal
	err := row.Scan(&r.ID, &r.OriginalTransactionID, &r.TransactionID,
		&r.Amount, &r.Currency, &r.Reason, &r.IdempotencyKey,
		&r.FullRemaining, &r.CreatedAt)
	if err != nil {
		return ledger.Reversal{}, err
	}
	return r, nil
}

func entriesEqual(a, b []ledger.Entry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// newReversalID returns "rev_" + 128 bits of hex, like transaction
// and hold IDs: unique without coordination between instances.
func newReversalID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate reversal id: %w", err)
	}
	return "rev_" + hex.EncodeToString(b[:]), nil
}
