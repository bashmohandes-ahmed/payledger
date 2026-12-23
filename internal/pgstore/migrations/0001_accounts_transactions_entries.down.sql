-- Reverse of 0001. Dropping entries first because it references the other
-- two tables. This destroys ledger history; it exists for disposable
-- environments and migration testing, not for production rollback of a
-- live ledger (that would be a restore-from-backup decision).

DROP TABLE IF EXISTS entries;
DROP TABLE IF EXISTS transactions;
DROP TABLE IF EXISTS accounts;
