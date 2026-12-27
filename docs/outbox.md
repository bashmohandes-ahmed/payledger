# Transactional outbox & relay

Day 4: every posting and account opening in **Postgres mode** writes
a domain event in the same database transaction as the ledger
change, and a relay process delivers those events at least once.
Design rationale: [ADR 0003](adr/0003-transactional-outbox.md).

> **Journal / in-memory mode has no outbox.** The default journal
> store is single-process and runs no relay, so no events are
> produced or delivered there. If consumers need events, run
> Postgres mode ([docs/postgres.md](postgres.md)) plus the relay.
> The relay refuses to start without `PAYLEDGER_DATABASE_URL`
> instead of pretending otherwise.

## Events

| Type | Aggregate | Emitted when |
|---|---|---|
| `account_opened` | account | `OpenAccount` creates the account |
| `transaction_posted` | transaction | `Post` commits a new transaction (capture included) |
| `hold_reserved` | hold | `ReserveHold` earmarks funds (Day 5) |
| `hold_captured` | hold | capture settles a hold; payload links the capture transaction |
| `hold_released` | hold | `ReleaseHold` frees a reservation |
| `hold_expired` | hold | a due hold is materialised expired (on touch or sweep) |
| `transaction_reversed` | reversal | a refund is issued against an original (Day 6); payload links original + reversing transaction, amount, reason and the refund position after this refund. The reversing transaction also emits `transaction_posted` |

Not emitted: idempotent retries (the original event already exists),
failed postings/reservations/refunds (nothing committed), and journal
import (`PostImported`/`EnsureAccount`/hold and reversal import —
history acknowledged in the journal era is not re-announced). The
refund `reason` is included in the `transaction_reversed` payload
because it is the audit text consumers reconcile against; the
idempotency key never is, and clients must not put secrets in the
reason. `hold_expired` can lag the
expiry instant until the account is touched or `ExpireHolds` sweeps;
the payload's `expires_at` is the effective time.

Delivered envelope (JSON; payload `version: 1`, amounts in integer
minor units):

```json
{
  "id": "evt_9f2c…",
  "seq": 42,
  "type": "transaction_posted",
  "aggregate_type": "transaction",
  "aggregate_id": "tx_…",
  "created_at": "2026-12-24T10:00:00Z",
  "attempt": 1,
  "payload": {
    "version": 1,
    "transaction_id": "tx_…",
    "currency": "EUR",
    "entries": [
      {"account": "alice", "amount": -2500},
      {"account": "bob", "amount": 2500}
    ],
    "posted_at": "2026-12-24T10:00:00Z"
  }
}
```

**Consumer contract:** delivery is at-least-once and may reorder
across relays/retries. Deduplicate on `id`, and do not assume a
later `seq` means earlier events have all arrived.

## Run the relay

```bash
go get github.com/jackc/pgx/v5          # once, see docs/postgres.md
export PAYLEDGER_DATABASE_URL=postgres://…

go run -tags pgxdriver ./cmd/payledger-migrate   # applies 0003_outbox

# Log publisher (default): one JSON envelope per line on stdout.
go run -tags pgxdriver ./cmd/payledger-outbox-relay

# HTTP publisher: POSTs the envelope; any 2xx = accepted.
go run -tags pgxdriver ./cmd/payledger-outbox-relay \
  -publisher http -url https://consumer.example/events
```

HTTP deliveries carry `X-PayLedger-Event-Id` and
`X-PayLedger-Event-Type` headers mirroring the envelope.

Run as many relays as you like — claims use `FOR UPDATE SKIP LOCKED`
with leases, so relays partition the queue. Each needs a distinct
`-owner` (default `hostname-pid`). Useful flags: `-batch 50`,
`-poll 1s`, `-lease 30s`, `-timeout 10s`, `-max-attempts 8`,
`-backoff-base 1s`, `-backoff-max 5m`, `-once` (one batch, exit).

## Retries and dead letters

A failed delivery retries with exponential backoff and ±20% jitter
(1s, 2s, 4s, … capped at 5m). After `-max-attempts` failures the
event dead-letters: it stops retrying and waits for an operator.

```bash
go run -tags pgxdriver ./cmd/payledger-outbox-relay -stats
# pending=3 leased=0 published=1204 dead_lettered=1 oldest_pending=2026-12-24T09:58:00Z

go run -tags pgxdriver ./cmd/payledger-outbox-relay -dead-letters
# one JSON event per line, including last_error

# After fixing the consumer:
go run -tags pgxdriver ./cmd/payledger-outbox-relay -requeue evt_9f2c…
```

Watch `oldest_pending`: a backlog whose head keeps ageing means the
relay or the consumer is down, whatever the counts say. Published
rows are retained as the delivery audit trail; prune old ones with
your own retention policy if the table grows.

## Integration test

The live-Postgres test (gated, disposable database only — see
[docs/postgres.md](postgres.md)) covers enqueue-on-post/open, no
event on duplicate/failed/import, two-owner claim leasing, settle,
dead-letter listing and requeue:

```bash
PAYLEDGER_TEST_DATABASE_URL=postgres://…/payledger_test \
  go test -tags pgxdriver ./internal/pgstore/ -run Integration -v
```

It has not been run against a live server yet (none was available
where Days 3–6 were built); Day 18's Compose stack will wire it into
a one-command check.
