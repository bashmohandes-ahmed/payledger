-- Transactional outbox: domain events written in the same database
-- transaction as the ledger change they describe.
--
-- Why a table instead of publishing from the posting code: a process
-- cannot atomically commit to Postgres and to a broker/HTTP endpoint.
-- Publishing after commit loses the event if the process dies in
-- between; publishing before commit announces money that may roll
-- back. Writing the event row inside the posting transaction makes
-- "the money moved" and "the event exists" one atomic fact, and a
-- separate relay process delivers rows afterwards, at least once.
-- Consumers must therefore deduplicate on the event id.
--
-- Rows are kept after publication (published_at set) as the delivery
-- audit trail; pruning old published rows is an operator decision,
-- not something the relay does silently.

CREATE TABLE outbox_events (
    id               TEXT PRIMARY KEY,
    -- Monotonic insertion order. created_at alone cannot order events
    -- written in the same microsecond or by skewed clocks; seq can.
    seq              BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    event_type       TEXT NOT NULL CHECK (event_type <> ''),
    aggregate_type   TEXT NOT NULL CHECK (aggregate_type <> ''),
    aggregate_id     TEXT NOT NULL CHECK (aggregate_id <> ''),
    -- One event per ledger fact: a retried posting must not enqueue a
    -- second transaction_posted, even if application code regresses.
    dedupe_key       TEXT NOT NULL UNIQUE,
    payload          JSONB NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL,
    -- Earliest time the relay may (re)try delivery; backoff moves it.
    available_at     TIMESTAMPTZ NOT NULL,
    -- Completed failed delivery attempts (a crash mid-delivery is
    -- recovered by lease expiry, not counted here).
    attempts         INT NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    -- Claim lease: while lease_until is in the future, only
    -- lease_owner may mark this row published/failed. Expired leases
    -- make the row claimable again, so a dead relay never wedges it.
    lease_owner      TEXT,
    lease_until      TIMESTAMPTZ,
    published_at     TIMESTAMPTZ,
    dead_lettered_at TIMESTAMPTZ,
    last_error       TEXT,
    CHECK (published_at IS NULL OR dead_lettered_at IS NULL),
    CHECK ((lease_owner IS NULL) = (lease_until IS NULL))
);

-- The relay's claim scan: unpublished, not dead-lettered, due now,
-- oldest first. Partial, so published history never slows claiming.
CREATE INDEX outbox_events_claim_idx
    ON outbox_events (available_at, seq)
    WHERE published_at IS NULL AND dead_lettered_at IS NULL;

-- "What happened to this account/transaction, in order?" for support
-- and reconciliation queries.
CREATE INDEX outbox_events_aggregate_idx
    ON outbox_events (aggregate_type, aggregate_id, seq);
