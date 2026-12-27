-- Reverse of 0005. Dropping reversals discards the refund links and
-- cumulative-cap accounting (the reversing transactions and their
-- entries remain, but nothing records what they refunded), so this
-- is for disposable environments and migration testing, like the
-- other down migrations — never a production rollback while refunds
-- exist.

DROP TRIGGER IF EXISTS reversals_within_original ON reversals;
DROP FUNCTION IF EXISTS payledger_check_reversal_within_original();
DROP TABLE IF EXISTS reversals;
