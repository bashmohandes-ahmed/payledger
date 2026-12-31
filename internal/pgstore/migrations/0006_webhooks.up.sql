-- Webhook endpoints and the delivery log (roadmap Day 8).
--
-- Honest scope: these tables define the durable shape, but the
-- pgstore wiring that reads/writes them is NOT built yet — delivery
-- currently runs on internal/webhook's in-memory store. The schema
-- lands now so the Go model and the tables are designed together
-- and reviewed as one contract, instead of the SQL being reverse-
-- engineered from Go structs later under time pressure.
--
-- The signing secret itself is never stored here. secret_ref names
-- where it lives in the deployment's secret manager; the dispatcher
-- resolves it to bytes in memory. A database leak therefore does
-- not hand out the keys that forge deliveries.

CREATE TABLE webhook_endpoints (
    id          TEXT PRIMARY KEY CHECK (id <> ''),
    url         TEXT NOT NULL CHECK (url <> ''),
    -- Reference into the secret manager, never the secret. Nullable
    -- only so the schema matches the Go model (in-memory/dev
    -- endpoints may carry bytes directly); the Postgres wiring,
    -- when built, must require it.
    secret_ref  TEXT CHECK (secret_ref IS NULL OR secret_ref <> ''),
    -- Subscription filter: empty array means every event type,
    -- matching webhook.Endpoint.Wants. No wildcard syntax.
    event_types TEXT[] NOT NULL DEFAULT '{}',
    -- Disabling pauses deliveries without deleting history.
    enabled     BOOLEAN NOT NULL DEFAULT true,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (updated_at >= created_at)
);

CREATE TABLE webhook_deliveries (
    id               TEXT PRIMARY KEY CHECK (id <> ''),
    -- RESTRICT, not CASCADE: the delivery log is an audit trail.
    -- Deleting an endpoint must not silently erase the record of
    -- what was sent to it; disable the endpoint instead.
    endpoint_id      TEXT NOT NULL REFERENCES webhook_endpoints(id) ON DELETE RESTRICT,
    -- The payload itself stays in outbox_events; this row is the
    -- delivery obligation/log, joined back when a retry needs the
    -- envelope. RESTRICT keeps owed deliveries from losing their
    -- event to an outbox prune.
    event_id         TEXT NOT NULL REFERENCES outbox_events(id) ON DELETE RESTRICT,
    event_type       TEXT NOT NULL CHECK (event_type <> ''),
    -- Completed attempts (first try counts once it has happened).
    attempt          INT NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    status           TEXT NOT NULL DEFAULT 'pending'
                     CHECK (status IN ('pending', 'delivered', 'failed', 'dead')),
    -- Earliest time the dispatcher may (re)try; backoff and
    -- Retry-After move it. Kept on terminal rows as the last
    -- scheduled time, for operator forensics.
    next_attempt_at  TIMESTAMPTZ NOT NULL,
    -- Last HTTP status received; NULL when no response arrived
    -- (DNS/connect/timeout) or nothing has been attempted yet.
    last_status_code INT CHECK (last_status_code IS NULL
                                OR (last_status_code >= 100 AND last_status_code <= 599)),
    -- Sanitised operator-facing failure text. Never the signing
    -- secret, never the response body (see dispatcher.go).
    last_error       TEXT,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    delivered_at     TIMESTAMPTZ,
    -- One delivery per (endpoint, event): fan-out retries collide
    -- here instead of double-delivering, same rule the in-memory
    -- store enforces.
    UNIQUE (endpoint_id, event_id),
    CHECK ((status = 'delivered') = (delivered_at IS NOT NULL)),
    CHECK (updated_at >= created_at)
);

-- The dispatcher's claim scan: due and not terminal, earliest due
-- first. Partial, so delivered/dead history never slows claiming.
-- (The Postgres claim will also need a lease like outbox_events —
-- lease_owner/lease_until — added with the pgstore wiring; the
-- in-memory store claims by construction and needs none.)
CREATE INDEX webhook_deliveries_claim_idx
    ON webhook_deliveries (next_attempt_at, created_at)
    WHERE status IN ('pending', 'failed');

-- "What did we send this endpoint, and what happened?" — the
-- per-endpoint delivery log, newest first for support.
CREATE INDEX webhook_deliveries_endpoint_idx
    ON webhook_deliveries (endpoint_id, created_at DESC);

-- "Everywhere this event was sent" — the per-event log.
CREATE INDEX webhook_deliveries_event_idx
    ON webhook_deliveries (event_id);
