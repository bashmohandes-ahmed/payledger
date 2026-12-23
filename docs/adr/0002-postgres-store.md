# ADR 0002: Postgres store, driver-agnostic over database/sql

Date: 2026-12-23
Status: accepted

## Context

Day 2's journal made one process durable. It cannot do what a payment
platform needs next: multiple instances posting concurrently, indexed
queries (statements, reconciliation), and operational tooling
(backups, point-in-time recovery). That is Postgres's job, and Day 3
builds the store: schema, migrations, transactional posting, and the
journal import path ADR 0001 promised.

## Decision

- **Schema** (`internal/pgstore/migrations/`, embedded in the binary):
  `accounts`, `transactions` (with `UNIQUE(idempotency_key)`),
  `entries` (append-only, `amount_minor BIGINT CHECK (<> 0)`, position
  preserved), plus `account_balances` and a deferred constraint
  trigger that refuses to commit a transaction whose entries do not
  sum to zero. Migrations are versioned up/down pairs with sha256
  checksums recorded in `schema_migrations`; editing an applied
  migration is detected as drift and refused. Each migration runs in
  its own transaction under an advisory lock, so concurrent migrators
  serialise and a failed migration leaves the previous schema intact.
- **Transactional posting** is one database transaction: lock touched
  account rows `FOR UPDATE` in ID order (same order for every
  posting, so no deadlocks), verify existence/currency, insert the
  transaction with `ON CONFLICT (idempotency_key) DO NOTHING
  RETURNING id` (a retry reads back the original ID,
  `duplicate=true`), insert all entries in one statement, apply net
  per-account deltas to `account_balances`, commit.
- **Entries are the source of truth; balances are a maintained
  cache**, updated in the same transaction as the entries. Balance
  reads stay O(1) as history grows, and `VerifyBalance` /
  `RecomputedBalance` fold the entries to prove the cache honest —
  the core of the Day 22 reconciliation job. The alternative (SUM on
  every read) is correct but makes the hottest read scan an account's
  whole history.
- **Driver-agnostic**: `internal/pgstore` takes a `*sql.DB` and uses
  only the standard library. The pgx driver registers itself from a
  build-tagged file (`-tags pgxdriver`) after
  `go get github.com/jackc/pgx/v5`. The default build and the full
  unit-test suite therefore need no network and no third-party code,
  and swapping drivers never touches ledger logic. SQLSTATEs are read
  through small interfaces, never parsed from message text.
- **Journal import** replays the Day 2 journal, validates it as a
  sequence first (accounts before use, balanced, unique keys — the
  same checks as crash recovery), then imports idempotently,
  preserving transaction IDs and timestamps. `--dry-run` validates
  and counts without writing. A torn tail is reported and its valid
  (acknowledged) prefix imported.
- **The HTTP server** serves from Postgres when
  `PAYLEDGER_DATABASE_URL` is set, and from the journal otherwise —
  the Day 2 default is unchanged. It checks migrations at startup and
  refuses a stale schema; it never auto-migrates, and it never falls
  back to the journal when Postgres was requested but unreachable or
  driverless (that would split one ledger across two stores).

## Verification, honestly

No Postgres server was available in the environment where Day 3 was
built, so no live-Postgres result is claimed. What is verified:
validation (including int64-overflow-safe zero-sum), SQL generation
(placeholders, lock ordering, idempotency clauses), migration
parsing/planning/drift detection, SQLSTATE error mapping, and journal
import planning/idempotency/torn-tail handling against a fake target
and a real journal file — all under `go vet` and `go test -race`. A
live integration test (migrate up/down, post, duplicate, balance
verification, journal import) is included and gated on
`PAYLEDGER_TEST_DATABASE_URL`; it must be run against a disposable
database before this store is trusted with real money, and Day 18's
Compose stack will make that a one-command check.

## Trade-offs

- **Row locks serialise postings per account.** Correct and simple;
  a hot account (a platform fee account) becomes a contention point.
  The known answers (partitioned sub-accounts, deferred aggregation)
  wait for Day 20 load numbers instead of guesses.
- **Random transaction IDs** (`tx_` + 128-bit hex) instead of a
  sequence: concurrent multi-instance posting needs no coordination.
  Journal-era sequential IDs survive import unchanged.
- **Down migrations destroy data** by design; they exist for
  disposable environments and migration testing. Rolling back a live
  ledger is a restore decision, not a migration.
