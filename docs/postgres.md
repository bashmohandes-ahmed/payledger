# Running PayLedger on Postgres

Day 3 added the Postgres store (`internal/pgstore`): schema,
migrations, transactional posting and journal import. The journal
remains the default store; Postgres is opt-in via
`PAYLEDGER_DATABASE_URL`. Design rationale: [ADR 0002](adr/0002-postgres-store.md).

## 1. Compile the driver in

`internal/pgstore` is driver-agnostic (`database/sql`, standard
library only), so the default build has no third-party dependencies.
Binaries that talk to Postgres need the pgx driver, registered behind
a build tag:

```bash
go get github.com/jackc/pgx/v5
go build -tags pgxdriver ./...
```

Without the tag, setting `PAYLEDGER_DATABASE_URL` fails fast at
startup with instructions — it never silently falls back to the
journal.

## 2. Migrate

Schema changes are an explicit operator action, never a side effect
of the server starting:

```bash
export PAYLEDGER_DATABASE_URL='postgres://payledger:secret@localhost:5432/payledger?sslmode=disable'

go run -tags pgxdriver ./cmd/payledger-migrate -status   # applied / pending
go run -tags pgxdriver ./cmd/payledger-migrate           # apply pending
go run ./cmd/payledger-migrate -list                     # embedded migrations, no DB needed
```

Migrations live in `internal/pgstore/migrations/` (embedded in the
binary), run one transaction each under an advisory lock, and record
a sha256 checksum in `schema_migrations`. Editing an applied
migration is detected as drift and refused — add a new migration
instead. `-down-to N` rolls back above version N and drops tables;
it is for disposable environments, not live ledgers.

| Migration | Contents |
|---|---|
| `0001_accounts_transactions_entries` | accounts, transactions (`UNIQUE(idempotency_key)`), entries (append-only, non-zero minor units) |
| `0002_balances_and_balance_guard` | maintained `account_balances` (backfilled from entries) + deferred trigger enforcing zero-sum per transaction at commit |
| `0003_outbox` | `outbox_events` transactional outbox (Day 4): events enqueued in the posting transaction, relay-claimed under lease — see [docs/outbox.md](outbox.md) |
| `0004_holds` | `holds` authorisations (Day 5): reserve/capture/release/expire, available = posted − active holds — see [docs/holds.md](holds.md) |
| `0005_reversals` | `reversals` refund links (Day 6): reversing transaction → original, cumulative cap trigger, UNIQUE idempotency key — see [docs/refunds-and-reversals.md](refunds-and-reversals.md) |

## 3. Import an existing journal

```bash
# 1. Validate and count first — writes nothing, needs no driver:
go run ./cmd/payledger-import-journal -dry-run -journal ./payledger.journal

# 2. Import (idempotent: safe to re-run after a partial failure):
go run -tags pgxdriver ./cmd/payledger-import-journal -journal ./payledger.journal
```

Transaction IDs (`tx_000001`, …) and timestamps are preserved. A torn
final record (crash mid-write in the journal era) is reported; the
valid, acknowledged prefix is imported and the tail discarded.

## 4. Serve from Postgres

```bash
PAYLEDGER_DATABASE_URL='postgres://...' go run -tags pgxdriver ./cmd/payledger
```

The server checks the schema is fully migrated and refuses to start
otherwise. Unset `PAYLEDGER_DATABASE_URL` and it serves from the
journal exactly as before (`PAYLEDGER_JOURNAL` semantics unchanged).
`PAYLEDGER_DATABASE_DRIVER` overrides the driver name (default
`pgx`).

## 5. Integration test

The live-Postgres test is gated so the default suite stays
dependency-free. Point it at a **disposable** database — it drops
and recreates the PayLedger tables:

```bash
PAYLEDGER_TEST_DATABASE_URL='postgres://localhost/payledger_test?sslmode=disable' \
  go test -tags pgxdriver ./internal/pgstore/ -run Integration -v
```

It covers migrate up/down/up, account opening, posting, idempotent
retry, maintained-vs-recomputed balance verification, journal
import, the outbox (enqueue, claim leasing, settle, dead-letter
requeue), holds, and reversals (partial/full-remaining refunds,
retry/conflict/over-refund refusal, refund-position reads, reversal
journal import). It has not been run against a live server yet
(none was available where Days 3–6 were built); Day 18's Compose
stack will wire it into a one-command check.

## Operational notes

- **Balances**: `account_balances` is a cache updated in the posting
  transaction; `entries` are the truth. `Store.VerifyBalance`
  compares the two per account.
- **Locking**: postings lock touched account rows `FOR UPDATE` in ID
  order — deadlock-free, but a single hot account serialises its
  postings. See ADR 0002 trade-offs.
- **Pool**: `pgstore.OpenDB` bounds the pool (25 open / 5 idle /
  30-minute lifetime) and pings at startup so bad configuration
  fails immediately, not on the first payment.
