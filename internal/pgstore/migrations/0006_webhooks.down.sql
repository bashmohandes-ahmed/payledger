-- Reverse of 0006. Dropping these tables discards endpoint
-- registrations and the delivery log (including deliveries still
-- owed), so this is for disposable environments and migration
-- testing, like the other down migrations — never a production
-- rollback while receivers still expect deliveries.

DROP TABLE IF EXISTS webhook_deliveries;
DROP TABLE IF EXISTS webhook_endpoints;
