-- Refunds and reversals (Day 6): a reversal is a new balanced
-- transaction (the reversing transaction) plus a row in this table
-- linking it back to the original transaction it refunds, with the
-- refunded amount and the client's reason. The original is never
-- edited or deleted; corrections are reversing entries, as the
-- append-only journal promised on Day 1.
--
-- The cumulative cap — partial refunds of one original can never
-- sum past what the original moved (its total net credit) — is
-- checked in Go under row locks (accounts in ID order, then the
-- original transaction row), and again here by a BEFORE INSERT
-- trigger, so even hand-written SQL cannot over-refund. The trigger
-- locks the original transaction row FOR UPDATE before summing, so
-- two concurrent inserts serialise on it instead of both reading
-- the same pre-refund total under READ COMMITTED. It also refuses
-- to reverse a reversal and to mix currencies.
--
-- idempotency_key is UNIQUE, mirroring transactions and holds: a
-- retried refund collides with the constraint instead of refunding
-- twice. full_remaining records that the client asked for "all
-- that remains" (amount_minor is still the resolved amount), which
-- is what an idempotent retry is matched against.

CREATE TABLE reversals (
    id                      TEXT PRIMARY KEY,
    original_transaction_id TEXT NOT NULL REFERENCES transactions (id) ON DELETE RESTRICT,
    -- One reversal per reversing transaction, and vice versa: the
    -- link is 1:1 between the refund record and its money movement.
    transaction_id          TEXT NOT NULL UNIQUE REFERENCES transactions (id) ON DELETE RESTRICT,
    amount_minor            BIGINT NOT NULL CHECK (amount_minor > 0),
    currency                CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    reason                  TEXT NOT NULL DEFAULT '' CHECK (char_length(reason) <= 500),
    idempotency_key         TEXT NOT NULL UNIQUE,
    full_remaining          BOOLEAN NOT NULL DEFAULT false,
    created_at              TIMESTAMPTZ NOT NULL,
    CHECK (original_transaction_id <> transaction_id)
);

-- "What refunds were issued against this transaction, in order?"
-- for support, reconciliation and the cumulative-cap sum.
CREATE INDEX reversals_original_idx
    ON reversals (original_transaction_id, created_at);

CREATE OR REPLACE FUNCTION payledger_check_reversal_within_original()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    original_currency CHAR(3);
    original_amount   BIGINT;
    already_refunded  BIGINT;
BEGIN
    -- Lock the original first: concurrent refunds of the same
    -- original serialise here, so the sum below is the true
    -- cumulative total, not a stale snapshot of it.
    SELECT currency INTO original_currency
    FROM transactions
    WHERE id = NEW.original_transaction_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'reversal % references unknown original transaction %',
            NEW.id, NEW.original_transaction_id
            USING ERRCODE = '23503';
    END IF;
    IF original_currency <> NEW.currency THEN
        RAISE EXCEPTION 'reversal % currency % does not match original %',
            NEW.id, NEW.currency, original_currency
            USING ERRCODE = '23514';
    END IF;
    IF EXISTS (SELECT 1 FROM reversals
               WHERE transaction_id = NEW.original_transaction_id) THEN
        RAISE EXCEPTION 'transaction % is a reversal and cannot itself be reversed',
            NEW.original_transaction_id
            USING ERRCODE = '23514';
    END IF;
    -- What the original moved: entries netted per account, positive
    -- nets summed. The same definition the Go code uses
    -- (ledger.RefundableAmount); keep the two in step.
    SELECT COALESCE(SUM(net), 0) INTO original_amount
    FROM (
        SELECT SUM(amount_minor) AS net
        FROM entries
        WHERE transaction_id = NEW.original_transaction_id
        GROUP BY account_id
    ) nets
    WHERE net > 0;
    SELECT COALESCE(SUM(amount_minor), 0) INTO already_refunded
    FROM reversals
    WHERE original_transaction_id = NEW.original_transaction_id;
    IF already_refunded + NEW.amount_minor > original_amount THEN
        RAISE EXCEPTION 'reversal % refunds % but only % of % remains on transaction %',
            NEW.id, NEW.amount_minor,
            original_amount - already_refunded, original_amount,
            NEW.original_transaction_id
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER reversals_within_original
    BEFORE INSERT ON reversals
    FOR EACH ROW
    EXECUTE FUNCTION payledger_check_reversal_within_original();
