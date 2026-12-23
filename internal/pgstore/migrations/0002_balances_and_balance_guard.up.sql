-- Maintained balances plus a database-level balance guard.
--
-- account_balances is a cache, not the source of truth: entries are.
-- The application updates this table in the same database transaction
-- that inserts the entries, so the two can never commit separately.
-- Keeping it maintained makes balance reads O(1) instead of a SUM over
-- an account's whole history; VerifyBalance (and the Day 22
-- reconciliation job) recomputes from entries and compares.
--
-- The deferred constraint trigger is defence in depth: even a buggy or
-- hand-written INSERT cannot commit a transaction whose entries do not
-- sum to zero. It is DEFERRABLE INITIALLY DEFERRED because entries are
-- inserted one statement after the transaction row, so the sum is only
-- meaningful at COMMIT.

CREATE TABLE account_balances (
    account_id    TEXT PRIMARY KEY REFERENCES accounts (id) ON DELETE RESTRICT,
    currency      CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    balance_minor BIGINT NOT NULL DEFAULT 0,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Backfill for accounts that already exist (e.g. imported before this
-- migration ran): balance is the fold over their entries.
INSERT INTO account_balances (account_id, currency, balance_minor)
SELECT a.id, a.currency, COALESCE(SUM(e.amount_minor), 0)
FROM accounts a
LEFT JOIN entries e ON e.account_id = a.id
GROUP BY a.id, a.currency;

CREATE OR REPLACE FUNCTION payledger_check_transaction_balanced()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    total BIGINT;
BEGIN
    SELECT COALESCE(SUM(amount_minor), 0) INTO total
    FROM entries
    WHERE transaction_id = NEW.transaction_id;
    IF total <> 0 THEN
        RAISE EXCEPTION 'transaction % entries sum to %, not zero',
            NEW.transaction_id, total
            USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER entries_must_balance
    AFTER INSERT ON entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    EXECUTE FUNCTION payledger_check_transaction_balanced();
