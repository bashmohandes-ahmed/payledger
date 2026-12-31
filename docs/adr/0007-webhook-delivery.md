# ADR 0007: Webhook delivery — classification, retry, delivery log

Date: 2026-12-29
Status: accepted

## Context

Day 8 is webhooks: signed payloads, retry with backoff, delivery
log. The signing core (HMAC-SHA256 over `"<timestamp>.<payload>"`,
`PayLedger-Signature: t=…,v1=…`, 5-minute replay window) landed on
2026-12-28 because it is the contract receivers code against. This
ADR covers the rest: how events fan out to endpoints, which
failures retry, and what the delivery log records.

The events already exist — the transactional outbox (ADR 0003)
writes them in the posting transaction and the relay delivers them
at-least-once. Webhooks are one more consumer of that stream, with
a twist the relay does not have: the receivers are other people's
servers, with their own uptime, rate limits and misconfigurations.

## Decision

- **Fan-out creates obligations, then a worker attempts them.**
  `Enqueue(event)` creates one delivery record per (enabled,
  subscribed endpoint), due immediately, and performs no HTTP.
  `ProcessDue()` claims due deliveries and attempts each once.
  Separating the two means retries are driven by a ticker, not by
  the arrival of the next event, and a slow receiver never blocks
  the code path that produced the event. `Dispatch` (enqueue +
  process) exists for immediate delivery. Fan-out is idempotent:
  one delivery per (endpoint, event), enforced by the store, so a
  relay retrying after a crash cannot double-deliver.
- **Classification is a short, explainable table.** 2xx delivered;
  429/5xx/network retryable; everything else (other 4xx, 3xx) dead
  immediately. The reasoning: a 4xx means the receiver understood
  the request and refused it — resending identical signed bytes
  cannot change the answer, it can only delay the human who needs
  to fix the endpoint. 429 is the one "ask again later" a receiver
  can send, and its `Retry-After` is honoured as a floor on the
  delay, capped at 1 hour so a broken or hostile receiver cannot
  park a delivery for a day. Redirects are not followed: following
  one would POST a signed payload to a host nobody registered.
- **Retry budget reuses the outbox schedule.** `outbox.Backoff`
  (1s doubling to a 5-minute cap, ±20% jitter), 8 attempts total —
  roughly four minutes of retries. Long enough for a receiver
  deploy, short enough that a broken endpoint surfaces the same
  hour instead of silently accumulating a day of undelivered
  payment events. Jitter matters more here than in the relay: one
  popular receiver going down fails many deliveries at once, and
  without jitter they would all retry in lockstep against it as it
  recovers.
- **Sign at send time, sign the exact bytes.** Each attempt
  re-marshals the envelope (attempt number incremented) and signs
  it fresh; a signature minted at enqueue would be outside the
  5-minute replay window by the first retry. Headers carry event
  ID/type and delivery ID so receivers route and dedupe without
  parsing the body. Delivery is at-least-once; receivers dedupe on
  event ID.
- **Endpoints are validated like they matter.** HTTPS required
  (loopback HTTP allowed for local development only), no URL
  userinfo or fragments, non-empty secret, filter entries must be
  known event types (a typo must fail at registration, not as
  silent non-delivery). Empty filter means all types. Disabling an
  endpoint defers its pending deliveries without consuming
  attempts; re-enabling resumes them.
- **The delivery log is an audit record, not a data copy.** One
  record per (endpoint, event): status
  (`pending`/`failed`/`delivered`/`dead`), attempts, next attempt,
  last status code, last error, timestamps. It never contains the
  signing secret, the response body, or the endpoint URL —
  transport errors are stripped of the URL (which can carry
  tokens) before recording, and `Endpoint.String`/`GoString`
  redact the secret so a stray `%v` cannot leak it. `failed` (will
  retry) and `dead` (needs a human) are distinct statuses because
  they demand different responses.
- **Schema now, Postgres wiring next.** Migration `0006_webhooks`
  defines `webhook_endpoints` and `webhook_deliveries` matching the
  Go model: `secret_ref` only (never the secret), `UNIQUE
  (endpoint_id, event_id)`, status CHECK, delivered-at consistency
  CHECK, partial claim index, per-endpoint/per-event log indexes,
  `ON DELETE RESTRICT` so deleting an endpoint or pruning the
  outbox cannot erase owed deliveries or their history. Designing
  the tables with the Go model, in the same change, keeps the two
  from drifting. But the pgstore implementation of `webhook.Store`
  is deliberately not in this change: it needs claim leases
  (like `outbox_events`) and secret resolution, and shipping it
  untested against a live Postgres would repeat the exact
  overclaim Days 3–6 were careful to avoid.

## Verification, honestly

Verified under `go vet` and `go test ./... -race` with `httptest`
receivers and an injected clock (no sleep-based timing): signed
delivery verified receiver-side via `webhook.Verify`, headers and
envelope attempt numbering, repeat-`Dispatch` idempotency, filter
matching and disabled-endpoint skipping, 500-then-success retry at
the exact backoff time, permanent 4xx (400/401/404/422) dead after
one attempt, redirect not followed and dead, 429 `Retry-After`
honoured/capped/floored by backoff, HTTP-date `Retry-After`,
max-attempts exhaustion, network-error retry with secret/URL-token
absent from the log, disable-after-enqueue deferral and resume,
concurrent dispatchers delivering exactly once each, endpoint
validation (HTTPS/loopback/userinfo/fragment/port/secret/filter),
store claiming partitioning under concurrency, and migration 0006
shape pinned in `migrations_test.go`.

Not verified: anything against a live Postgres (none available in
this environment, same limit as Days 3–7). The migration SQL has
not been executed; the gated integration test does not cover
webhooks yet because there is no pgstore wiring to test.

## Trade-offs

- **In-memory store.** Registrations and the log die with the
  process. Accepted for this increment because the alternative —
  rushing the Postgres store without a live database to verify
  against — trades a stated limit for an unstated one. The
  `Store` interface is the seam; the dispatcher does not change
  when the durable implementation lands.
- **Sequential attempts.** One batch is attempted one delivery at
  a time, so one slow receiver (bounded by the 10s timeout) delays
  the rest of the batch. The claim contract allows running several
  dispatchers today; intra-dispatcher parallelism waits until
  there is load data to size it.
- **408 treated as permanent.** A receiver that times out usually
  closes the connection (network error, retried) rather than
  answering 408. Keeping 429 as the only retryable 4xx keeps the
  rule explainable to integrators.
- **No endpoint auto-disable or dead-letter requeue yet.** Both
  are operator tooling that belongs with the durable store and
  the admin dashboard (Day 26); the log already records everything
  they will need.
- **No HTTP API for endpoint management.** Registration is a Go
  call until multi-tenancy (Day 25) gives endpoints an owner;
  exposing unowned endpoint creation over the API first would
  need to be undone.
