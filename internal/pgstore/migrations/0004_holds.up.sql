-- Holds / authorisations (Day 5): two-phase payments.
--
-- A hold reserves funds without moving them: posted balance
-- (account_balances) is untouched, available balance is posted minus
-- the sum of active, unexpired holds. Capture posts a real balanced
-- transaction (capture_transaction_id links to it) for all or part
-- of the amount; the uncaptured remainder is released by the state
-- transition itself, since only 'active' rows reserve funds.
-- Release and expiry settle without a transaction.
--
-- State consistency is enforced in the schema, not just in Go:
-- captured requires a positive captured amount, a capture
-- transaction and a settlement time; every other settled state
-- requires captured_amount_minor = 0 and no capture transaction.
-- Idempotency keys are UNIQUE for both phases, mirroring
-- transactions.idempotency_key: a retried reserve/capture collides
-- with the constraint instead of reserving/charging twice.

CREATE TABLE holds (
    id                     TEXT PRIMARY KEY,
    account_id             TEXT NOT NULL REFERENCES accounts (id) ON DELETE RESTRICT,
    destination_id         TEXT NOT NULL REFERENCES accounts (id) ON DELETE RESTRICT,
    amount_minor           BIGINT NOT NULL CHECK (amount_minor > 0),
    captured_amount_minor  BIGINT NOT NULL DEFAULT 0
        CHECK (captured_amount_minor >= 0 AND captured_amount_minor <= amount_minor),
    currency               CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    state                  TEXT NOT NULL DEFAULT 'active'
        CHECK (state IN ('active', 'captured', 'released', 'expired')),
    idempotency_key        TEXT NOT NULL UNIQUE,
    capture_idempotency_key TEXT UNIQUE,
    capture_transaction_id TEXT REFERENCES transactions (id) ON DELETE RESTRICT,
    created_at             TIMESTAMPTZ NOT NULL,
    expires_at             TIMESTAMPTZ,
    settled_at             TIMESTAMPTZ,
    CHECK (account_id <> destination_id),
    CHECK (expires_at IS NULL OR expires_at > created_at),
    CHECK (
        (state = 'active'   AND captured_amount_minor = 0
            AND capture_transaction_id IS NULL AND settled_at IS NULL)
        OR (state = 'captured' AND captured_amount_minor > 0
            AND capture_transaction_id IS NOT NULL AND settled_at IS NOT NULL)
        OR (state IN ('released', 'expired') AND captured_amount_minor = 0
            AND capture_transaction_id IS NULL AND settled_at IS NOT NULL)
    )
);

-- Available-balance reads sum one account's active holds; partial,
-- so settled history never slows the hot path.
CREATE INDEX holds_active_account_idx
    ON holds (account_id)
    WHERE state = 'active';

-- The expiry sweep scans due active holds by expiry time.
CREATE INDEX holds_expiry_idx
    ON holds (expires_at)
    WHERE state = 'active' AND expires_at IS NOT NULL;

-- "Which holds pay this merchant?" for support/reconciliation.
CREATE INDEX holds_destination_idx ON holds (destination_id, created_at);
