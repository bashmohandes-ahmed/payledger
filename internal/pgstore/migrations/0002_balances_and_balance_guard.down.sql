-- Reverse of 0002: drop the guard first, then the maintained balances.
-- Entries (the source of truth) are untouched, so balances can always
-- be rebuilt by re-applying the up migration.

DROP TRIGGER IF EXISTS entries_must_balance ON entries;
DROP FUNCTION IF EXISTS payledger_check_transaction_balanced();
DROP TABLE IF EXISTS account_balances;
