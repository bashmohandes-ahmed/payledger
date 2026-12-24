-- Reverse of 0003. Dropping the outbox discards undelivered events,
-- so this is for disposable environments and migration testing, like
-- the other down migrations — never a production rollback while
-- events are still owed to consumers.

DROP TABLE IF EXISTS outbox_events;
