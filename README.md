# PayLedger

**A double-entry payment ledger engine in Go** — the core system every fintech, bank and payment company runs on, built to production standards.

Money movement is unforgiving: balances must never drift, retries must never double-charge, and every cent must be traceable. PayLedger implements the ledger heart of a payment system:

- **Double-entry accounting** — every transaction balances to zero across accounts; unbalanced entries are rejected.
- **Integer minor units** — amounts are `int64` cents, never floats. No rounding drift, ever.
- **Idempotency keys** — a retried payment is acknowledged, never applied twice.
- **Append-only journal** — entries are immutable; corrections are reversing entries, preserving the full audit trail.
- **Durable by default** — every mutation is write-ahead logged to an append-only journal file (CRC-checked, fsynced before acknowledgement) and replayed on startup, so balances and idempotency survive restarts and crashes.
- **Multi-currency** — accounts are currency-scoped; cross-currency entries are rejected (FX is a separate, explicit step).
- **Concurrency-safe** — a single mutex-guarded journal with race-detector-clean tests.
- **Transactional outbox** (Postgres mode) — `account_opened`,
  `transaction_posted`, `hold_*` and `transaction_reversed` events
  written in the same transaction as the ledger change, delivered
  at-least-once by a lease-claiming relay with backoff and
  dead-letter handling.
- **Holds / authorisations** — two-phase payments: reserve against
  available balance (posted − active holds), then capture all or
  part (capture posts a real balanced transaction, remainder
  released) or release; optional expiry. Same semantics in journal
  and Postgres modes — see [docs/holds.md](docs/holds.md).
- **Refunds and reversals** — a refund is a new balanced reversing
  transaction linked to the original, never an edit. Partial
  refunds accumulate against a cumulative cap (never past what the
  original moved, even under concurrent refunds); multi-account
  originals reverse in full by exact mirroring; a reversal cannot
  itself be reversed. Same semantics in journal and Postgres modes
  — see [docs/refunds-and-reversals.md](docs/refunds-and-reversals.md).

## Why Go

Go is the language of payment and infrastructure teams at companies across Germany (fintech Berlin/Munich), Canada (Toronto/Waterloo) and the US: fast, statically typed, excellent concurrency, trivial deployment.

## Run

```bash
go test ./... -race        # full test suite with race detector
go run ./cmd/payledger     # HTTP API on :8080
```

```bash
# open accounts
curl -XPOST localhost:8080/v1/accounts -d '{"id":"alice","currency":"EUR"}'
curl -XPOST localhost:8080/v1/accounts -d '{"id":"bob","currency":"EUR"}'
# move 25.00 EUR alice -> bob (idempotent)
curl -XPOST localhost:8080/v1/transactions -d '{
  "idempotency_key":"pay-123","currency":"EUR",
  "entries":[{"account":"alice","amount":-2500},{"account":"bob","amount":2500}]}'
curl localhost:8080/v1/accounts/bob/balance
# two-phase: reserve 10.00 of bob's money for alice, capture 4.00
curl -XPOST localhost:8080/v1/holds -d '{
  "idempotency_key":"auth-1","account":"bob","destination":"alice",
  "amount_minor":1000}'
curl localhost:8080/v1/accounts/bob/balance   # posted/held/available
curl -XPOST localhost:8080/v1/holds/<hold-id>/capture -d '{
  "idempotency_key":"cap-1","amount_minor":400}'
# refund part of a payment (omit amount_minor to refund the rest)
curl -XPOST localhost:8080/v1/transactions/<tx-id>/reversals -d '{
  "idempotency_key":"refund-1","amount_minor":1000,"reason":"item returned"}'
curl localhost:8080/v1/transactions/<tx-id>   # refunded / remaining
```

## Persistence

State is durable by default. On startup the server replays its journal —
an append-only file of CRC-checked JSON records (`account_opened`,
`transaction_posted`) — to rebuild accounts, balances and idempotency
keys, then appends (and fsyncs) each new mutation *before* acknowledging
it. A crash mid-write leaves a torn final record, which recovery detects,
discards and truncates; acknowledged money movement is never lost. See
[ADR 0001](docs/adr/0001-append-only-journal.md) for the design and why
this comes before Postgres.

| `PAYLEDGER_JOURNAL` | Behaviour |
|---|---|
| unset | journal at `./payledger.journal` |
| a path | journal at that path (parent dirs created) |
| `off` | in-memory only; state lost on exit |

```bash
PAYLEDGER_JOURNAL=/var/lib/payledger/journal.log go run ./cmd/payledger
```

### Postgres (optional)

Set `PAYLEDGER_DATABASE_URL` and the same API serves from Postgres
instead of the journal: accounts/transactions/entries tables,
idempotency enforced by a UNIQUE constraint, posting in one database
transaction with row-locked accounts and maintained balances, plus a
deferred trigger that refuses unbalanced transactions at commit.
Schema changes are explicit (`cmd/payledger-migrate`), and an
existing journal imports idempotently (`cmd/payledger-import-journal
-dry-run` first). The store is driver-agnostic over `database/sql`;
the pgx driver compiles in behind a build tag so the default build
stays dependency-free. Full runbook: [docs/postgres.md](docs/postgres.md);
design: [ADR 0002](docs/adr/0002-postgres-store.md).

### Transactional outbox (Postgres mode)

Postings and account openings enqueue domain events in the same
database transaction as the money movement — an event exists if and
only if the posting committed — and `cmd/payledger-outbox-relay`
delivers them (log lines or HTTP POST) at least once, with claim
leases, exponential backoff and operator-requeueable dead letters.
Journal/in-memory mode produces no events; that limit is stated, not
hidden. Runbook: [docs/outbox.md](docs/outbox.md); design:
[ADR 0003](docs/adr/0003-transactional-outbox.md).

Amounts cross the API as integer minor units; `internal/money` converts
decimal strings to minor units (and back) with correct ISO 4217 exponents
— including zero-decimal JPY/KRW and three-decimal KWD/BHD — rejecting
excess precision instead of rounding.

## Roadmap

Full 30-day plan in [docs/ROADMAP.md](docs/ROADMAP.md); daily progress in
[BUILD_LOG.md](BUILD_LOG.md).

- Day 1: ledger core, HTTP API, tests ✅
- Day 2: durable append-only journal, crash recovery, money helpers ✅
- Day 3: Postgres store — schema, migrations, transactional posting, journal import ✅
- Day 4: transactional outbox + relay (leases, backoff, dead-letter) ✅
- Day 5: holds/authorisations — reserve/capture/release, available vs posted ✅
- Day 6: refunds and reversals — reversing entries linked to the original, cumulative cap ✅
- Webhooks with signed payloads + retry/backoff
- FX conversion service, fees, limits & fraud checks
- Load tests with published numbers, OpenAPI spec, Docker/Kubernetes

## Author

Ahmed Farag — https://bashmohandes-ahmed.github.io/
