-- Reverse of 0004. Dropping holds discards active reservations
-- (funds they earmarked become available again), so this is for
-- disposable environments and migration testing, like the other
-- down migrations — never a production rollback while holds are
-- outstanding.

DROP TABLE IF EXISTS holds;
