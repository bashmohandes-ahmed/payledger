package pgstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/outbox"
)

// Transactional outbox (Day 4, ADR 0003): posting and account-opening
// enqueue their event inside the same database transaction as the
// ledger change, so an event exists if and only if the money moved.
// A relay (internal/outbox.Relay, cmd/payledger-outbox-relay) claims
// rows under a lease and delivers them at least once.
//
// Store implements outbox.Store. Journal import deliberately enqueues
// nothing: imported history was already acknowledged in the journal
// era, and replaying it as fresh events would double-notify every
// consumer (see PostImported / EnsureAccount).

const (
	queryInsertOutboxEvent = `
		INSERT INTO outbox_events
			(id, event_type, aggregate_type, aggregate_id, dedupe_key,
			 payload, created_at, available_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`

	// Claim: pick due, unpublished, non-dead rows whose lease is free
	// or expired, oldest first, locking them with SKIP LOCKED so
	// concurrent relays partition the queue instead of contending.
	// The UPDATE stamps the lease in the same statement — there is
	// no window where a row is selected but not yet owned.
	queryClaimOutboxEvents = `
		WITH candidates AS (
			SELECT id FROM outbox_events
			WHERE published_at IS NULL
			  AND dead_lettered_at IS NULL
			  AND available_at <= $3
			  AND (lease_until IS NULL OR lease_until <= $3)
			ORDER BY seq
			LIMIT $4
			FOR UPDATE SKIP LOCKED
		)
		UPDATE outbox_events e
		SET lease_owner = $1, lease_until = $2
		FROM candidates c
		WHERE e.id = c.id
		RETURNING e.id, e.seq, e.event_type, e.aggregate_type,
			e.aggregate_id, e.dedupe_key, e.payload, e.created_at,
			e.available_at, e.attempts, e.lease_owner, e.lease_until,
			e.published_at, e.dead_lettered_at, e.last_error`

	// Settle statements are lease-guarded: only the owner that
	// claimed the row may settle it. Zero rows affected means the
	// lease was lost (expired and reclaimed) — ErrLeaseLost.
	queryMarkOutboxPublished = `
		UPDATE outbox_events
		SET published_at = $3, lease_owner = NULL, lease_until = NULL
		WHERE id = $1 AND lease_owner = $2 AND published_at IS NULL
		  AND dead_lettered_at IS NULL`

	queryMarkOutboxFailed = `
		UPDATE outbox_events
		SET attempts = attempts + 1,
		    available_at = $4,
		    last_error = $3,
		    dead_lettered_at = CASE WHEN $5 THEN $6 ELSE NULL END,
		    lease_owner = NULL, lease_until = NULL
		WHERE id = $1 AND lease_owner = $2 AND published_at IS NULL
		  AND dead_lettered_at IS NULL`

	queryOutboxStats = `
		SELECT
			COUNT(*) FILTER (WHERE published_at IS NULL AND dead_lettered_at IS NULL),
			COUNT(*) FILTER (WHERE published_at IS NULL AND dead_lettered_at IS NULL
				AND lease_until IS NOT NULL AND lease_until > $1),
			COUNT(*) FILTER (WHERE published_at IS NOT NULL),
			COUNT(*) FILTER (WHERE dead_lettered_at IS NOT NULL),
			MIN(created_at) FILTER (WHERE published_at IS NULL AND dead_lettered_at IS NULL)
		FROM outbox_events`

	queryDeadLetters = `
		SELECT id, seq, event_type, aggregate_type, aggregate_id,
			dedupe_key, payload, created_at, available_at, attempts,
			lease_owner, lease_until, published_at, dead_lettered_at,
			last_error
		FROM outbox_events
		WHERE dead_lettered_at IS NOT NULL
		ORDER BY dead_lettered_at, seq
		LIMIT $1`

	// Operator requeue: a dead letter goes back to fresh (attempts
	// reset, due now) only by explicit action, never automatically —
	// the consumer bug that killed it needs a human to have fixed it.
	queryRequeueDeadLetter = `
		UPDATE outbox_events
		SET attempts = 0, available_at = $2, dead_lettered_at = NULL,
		    lease_owner = NULL, lease_until = NULL, last_error = NULL
		WHERE id = $1 AND dead_lettered_at IS NOT NULL`
)

// enqueueOutboxTx inserts ev inside tx. Called by posting/account
// code before commit; if it fails the whole ledger change rolls
// back, which is exactly the atomicity the outbox exists for.
func enqueueOutboxTx(ctx context.Context, tx *sql.Tx, ev outbox.Event) error {
	if err := ev.Validate(); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, queryInsertOutboxEvent,
		ev.ID, string(ev.Type), ev.AggregateType, ev.AggregateID,
		ev.DedupeKey, []byte(ev.Payload), ev.CreatedAt, ev.AvailableAt,
	); err != nil {
		return fmt.Errorf("enqueue outbox event %s (%s): %w", ev.ID, ev.Type, MapError(err))
	}
	return nil
}

// Claim leases up to limit due events to owner until leaseUntil.
// Implements outbox.Store.
func (s *Store) Claim(ctx context.Context, owner string, limit int, now, leaseUntil time.Time) ([]outbox.Event, error) {
	if owner == "" {
		return nil, errors.New("outbox claim owner is empty")
	}
	if limit <= 0 {
		return nil, errors.New("outbox claim limit must be positive")
	}
	rows, err := s.db.QueryContext(ctx, queryClaimOutboxEvents, owner, leaseUntil, now, limit)
	if err != nil {
		return nil, fmt.Errorf("claim outbox events: %w", MapError(err))
	}
	defer rows.Close()
	return scanOutboxEvents(rows)
}

// MarkPublished records successful delivery. Implements outbox.Store.
func (s *Store) MarkPublished(ctx context.Context, id, owner string, at time.Time) error {
	return s.settleOutbox(ctx, queryMarkOutboxPublished, id, owner, at)
}

// MarkFailed records a failed attempt: attempts increments, the next
// try is scheduled at nextAvailable, and dead=true dead-letters the
// event instead. Implements outbox.Store.
func (s *Store) MarkFailed(ctx context.Context, id, owner string, cause error, nextAvailable time.Time, dead bool) error {
	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	// last_error is for operators; cap it so a consumer returning a
	// megabyte of HTML cannot bloat the row on every retry.
	if len(msg) > 2000 {
		msg = msg[:2000]
	}
	res, err := s.db.ExecContext(ctx, queryMarkOutboxFailed,
		id, owner, msg, nextAvailable, dead, nextAvailable)
	if err != nil {
		return fmt.Errorf("mark outbox event %s failed: %w", id, MapError(err))
	}
	return checkSettled(res, id)
}

func (s *Store) settleOutbox(ctx context.Context, query, id, owner string, at time.Time) error {
	res, err := s.db.ExecContext(ctx, query, id, owner, at)
	if err != nil {
		return fmt.Errorf("settle outbox event %s: %w", id, MapError(err))
	}
	return checkSettled(res, id)
}

func checkSettled(res sql.Result, id string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("settle outbox event %s: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", outbox.ErrLeaseLost, id)
	}
	return nil
}

// OutboxStats is the operator snapshot: how much is owed, in flight,
// done, and dead. OldestPending is the age signal that matters — a
// growing backlog with an old head means the relay or consumer is
// down, whatever the counts say.
type OutboxStats struct {
	Pending       int64
	Leased        int64
	Published     int64
	DeadLettered  int64
	OldestPending *time.Time
}

// OutboxStats reads the snapshot as of now (for the leased count).
func (s *Store) OutboxStats(ctx context.Context, now time.Time) (OutboxStats, error) {
	var st OutboxStats
	var oldest sql.NullTime
	err := s.db.QueryRowContext(ctx, queryOutboxStats, now).Scan(
		&st.Pending, &st.Leased, &st.Published, &st.DeadLettered, &oldest)
	if err != nil {
		return st, fmt.Errorf("outbox stats: %w", MapError(err))
	}
	if oldest.Valid {
		t := oldest.Time
		st.OldestPending = &t
	}
	return st, nil
}

// DeadLetters lists dead-lettered events, oldest first, for operator
// inspection before a requeue.
func (s *Store) DeadLetters(ctx context.Context, limit int) ([]outbox.Event, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, queryDeadLetters, limit)
	if err != nil {
		return nil, fmt.Errorf("list dead letters: %w", MapError(err))
	}
	defer rows.Close()
	return scanOutboxEvents(rows)
}

// RequeueDeadLetter returns one dead-lettered event to the pending
// queue with attempts reset. Unknown or not-dead ids return
// outbox.ErrEventNotFound — requeueing a live event would reset its
// backoff and lease under a working relay.
func (s *Store) RequeueDeadLetter(ctx context.Context, id string, now time.Time) error {
	res, err := s.db.ExecContext(ctx, queryRequeueDeadLetter, id, now)
	if err != nil {
		return fmt.Errorf("requeue outbox event %s: %w", id, MapError(err))
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("requeue outbox event %s: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s (unknown or not dead-lettered)", outbox.ErrEventNotFound, id)
	}
	return nil
}

func scanOutboxEvents(rows *sql.Rows) ([]outbox.Event, error) {
	var out []outbox.Event
	for rows.Next() {
		var (
			ev             outbox.Event
			typ            string
			payload        []byte
			leaseOwner     sql.NullString
			leaseUntil     sql.NullTime
			publishedAt    sql.NullTime
			deadLetteredAt sql.NullTime
			lastError      sql.NullString
		)
		if err := rows.Scan(&ev.ID, &ev.Seq, &typ, &ev.AggregateType,
			&ev.AggregateID, &ev.DedupeKey, &payload, &ev.CreatedAt,
			&ev.AvailableAt, &ev.Attempts, &leaseOwner, &leaseUntil,
			&publishedAt, &deadLetteredAt, &lastError); err != nil {
			return nil, fmt.Errorf("scan outbox event: %w", err)
		}
		ev.Type = outbox.EventType(typ)
		ev.Payload = json.RawMessage(payload)
		ev.LeaseOwner = leaseOwner.String
		ev.LeaseUntil = nullTimePtr(leaseUntil)
		ev.PublishedAt = nullTimePtr(publishedAt)
		ev.DeadLetteredAt = nullTimePtr(deadLetteredAt)
		ev.LastError = strings.TrimSpace(lastError.String)
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read outbox events: %w", MapError(err))
	}
	return out, nil
}

func nullTimePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

// Compile-time proof the Postgres store satisfies the relay's Store.
var _ outbox.Store = (*Store)(nil)
