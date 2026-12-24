# ADR 0003: Transactional outbox, relay-delivered at least once

Date: 2026-12-24
Status: accepted

## Context

A ledger nobody hears about is only half a payment system: receipts,
notifications, fraud checks, statements and webhooks (Day 8) all need
to learn that money moved. The naive options both lose:

- **Publish after commit** — crash between commit and publish and the
  event is gone forever, while the money moved.
- **Publish before commit** — announce a posting that then rolls
  back, and consumers act on money that never moved.

No ordering of two independent writes fixes this; the event has to
be part of the same atomic write as the posting.

## Decision

- **Outbox table** (`outbox_events`, migration 0003). `Post` enqueues
  a `transaction_posted` event and `OpenAccount` an
  `account_opened` event inside the same database transaction as the
  entries/balances. Event exists ⇔ ledger change committed. A
  `UNIQUE(dedupe_key)` per ledger fact makes a duplicate enqueue a
  constraint violation, not a duplicate notification; idempotent
  retries return before enqueueing and emit nothing.
- **Payloads are versioned JSON** (`version: 1`) carrying the full
  balanced entry set in minor units, so consumers can rebuild state
  from events alone. The client's idempotency key is not included —
  it is a retry token, not domain data.
- **A separate relay process** (`cmd/payledger-outbox-relay`,
  `internal/outbox`) claims due rows under a lease
  (`FOR UPDATE SKIP LOCKED`, oldest `seq` first), publishes through a
  `Publisher` interface (log lines, or HTTP POST of the envelope),
  and settles each row lease-guarded: published, or failed with
  exponential backoff + jitter, or dead-lettered after
  `max-attempts` (default 8, ~4 minutes of retries). Any number of
  relays can run; claims partition the queue and expired leases make
  crashed relays' rows claimable again. One poison event never blocks
  the batch behind it.
- **Delivery is at-least-once, and that is the contract.** A crash
  after a successful publish but before recording it redelivers the
  same event ID. Consumers deduplicate on the envelope `id` (also the
  `X-PayLedger-Event-Id` header for HTTP). Exactly-once delivery to
  an external system is not a thing this — or any — design can
  honestly promise.
- **Ordering is per-relay seq order, not global.** One relay delivers
  in insertion order; concurrent relays can interleave, and a
  retried event can arrive after newer ones. Consumers must key on
  aggregate + event ID and tolerate reordering, or run a single relay
  if they truly need a total order.
- **Journal import emits nothing.** Imported accounts/transactions
  were acknowledged in the journal era; announcing them as fresh
  events would double-notify consumers. `PostImported` and
  `EnsureAccount` therefore enqueue no events.
- **Journal/in-memory mode has no outbox.** It is a single-process
  store with no relay; the relay tool refuses to start without
  `PAYLEDGER_DATABASE_URL` rather than idle-delivering nothing.
  Events are a Postgres-mode guarantee, stated plainly in
  `docs/outbox.md`.
- **Dead letters are operator territory.** They are listed and
  requeued explicitly (`-dead-letters`, `-requeue`), never retried
  automatically — the consumer bug that killed the event needs a
  human to have fixed it first. Published rows are kept as the
  delivery audit trail; pruning is an operator decision.

## Verification, honestly

Verified under `go vet` and `go test ./... -race`: event/payload
construction and validation, envelope shape, backoff doubling/cap/
jitter bounds, relay publish order, failure→backoff→dead-letter,
lease-lost handling, config validation, log/HTTP publishers
(including non-2xx), relay CLI option validation, and the claim/
settle SQL's load-bearing clauses (`SKIP LOCKED`, lease guards,
dedupe key).

Not verified: anything against a live Postgres — none was available
in this environment (same limit as Day 3). The gated integration
test now also covers enqueue-on-post/open, no event on duplicate/
failed/import, claim leasing between two owners, settle, dead-letter
listing and requeue; it must run against a disposable database
(`PAYLEDGER_TEST_DATABASE_URL`, see `docs/postgres.md`) before real
consumers trust these events. Day 18's Compose stack makes that one
command.

## Trade-offs

- **Polling relay, not LISTEN/NOTIFY or logical decoding.** Polling
  (default 1s) is simple, portable across drivers, and fast enough
  for payment notifications; it costs a small indexed query per
  interval per relay. If latency ever matters more than simplicity,
  `LISTEN/NOTIFY` on insert is the known upgrade and changes no
  consumer contract.
- **Events accumulate.** Keeping published rows is audit-friendly but
  unbounded; a retention job (delete published older than N days) is
  an operational policy for Day 22/27 territory, not silently built
  into the relay.
- **HTTP publisher is not webhooks.** No signing, no per-subscriber
  routing — that is Day 8, built on this relay so its retries inherit
  the outbox guarantees instead of reinventing them.
