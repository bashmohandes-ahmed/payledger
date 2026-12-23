-- PayLedger core schema: accounts, transactions, entries.
--
-- Amounts are BIGINT minor units (cents), never floats, matching the
-- in-memory ledger. Entries are append-only: there is deliberately no
-- UPDATE/DELETE path in the application, and ON DELETE RESTRICT keeps a
-- transaction or account from being removed out from under its entries.
-- Corrections are reversing transactions, never edits.

CREATE TABLE accounts (
    id         TEXT PRIMARY KEY,
    currency   CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE transactions (
    id              TEXT PRIMARY KEY,
    -- The idempotency key is the exactly-once guarantee: a retried POST
    -- collides with this UNIQUE constraint instead of double-applying.
    idempotency_key TEXT NOT NULL UNIQUE,
    currency        CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    created_at      TIMESTAMPTZ NOT NULL
);

CREATE TABLE entries (
    id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    transaction_id TEXT NOT NULL REFERENCES transactions (id) ON DELETE RESTRICT,
    account_id     TEXT NOT NULL REFERENCES accounts (id) ON DELETE RESTRICT,
    amount_minor   BIGINT NOT NULL CHECK (amount_minor <> 0),
    -- Position preserves the order the client submitted entries in, so a
    -- transaction reads back exactly as it was posted.
    position       INT NOT NULL CHECK (position >= 0),
    UNIQUE (transaction_id, position)
);

-- Balance recomputation and per-account statements scan by account.
CREATE INDEX entries_account_idx ON entries (account_id, transaction_id);
CREATE INDEX entries_transaction_idx ON entries (transaction_id);
CREATE INDEX transactions_created_at_idx ON transactions (created_at);
