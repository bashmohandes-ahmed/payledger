# Build Log

One shipped increment per day. Each entry says what landed, why, and how it
was verified — no placeholder features, no invented numbers.

## Day 1 — 2026-12-21: double-entry core + HTTP API

- `internal/ledger`: in-memory double-entry engine. Every transaction's
  entries must sum to zero, amounts are `int64` minor units (never floats),
  idempotency keys apply at most once and return the original transaction
  ID on retry, accounts are currency-scoped and cross-currency entries are
  rejected, and the journal is append-only (corrections will be reversing
  entries, never edits).
- `cmd/payledger`: HTTP API — `POST /v1/accounts`, `POST /v1/transactions`,
  `GET /v1/accounts/{id}/balance`.
- Tests: balanced transfer, unbalanced rejection, idempotent retry,
  currency mismatch, and 100 concurrent posts under the race detector
  proving money is conserved.

## Day 2 — 2026-12-22: durable journal, recovery, money helpers

- `internal/store`: append-only journal file (the write-ahead-log step
  before Postgres, see `docs/adr/0001-append-only-journal.md`). One
  newline-delimited JSON envelope per record with a CRC-32 checksum;
  `Append` fsyncs before returning, so acknowledged = on disk. `Replay`
  rebuilds state in order and stops cleanly at a torn or corrupt tail
  record, reporting how many records applied and whether the tail was
  truncated. Appending to a non-empty journal before replaying it — or
  with a torn tail still present — is refused.
- `internal/ledger`: write-ahead integration. `NewWithJournal` /
  `Recover` alongside the unchanged in-memory `New()`. `OpenAccount` and
  `Post` journal their record (`account_opened` / `transaction_posted`,
  with idempotency key, currency, entries, transaction ID, timestamp)
  before mutating memory; a journal failure leaves balances, the
  idempotency map and the ID sequence untouched, so the client can retry
  with the same key. `Recover` replays the journal, re-checking every
  invariant, and truncates a torn tail before accepting new writes.
- `internal/money`: minor-unit conversion without floats —
  `ParseMinor("25.00", "EUR") = 2500`, `FormatMinor` back — with ISO 4217
  validation and known exponents, including zero-decimal JPY/KRW and
  three-decimal KWD/BHD. Excess precision and float-style input (`1e3`,
  `1,000.00`) are rejected, never rounded. `OpenAccount` now validates
  currency codes.
- `cmd/payledger`: `PAYLEDGER_JOURNAL` env var (default
  `./payledger.journal`, `off` = in-memory), journal replayed and logged on
  startup, graceful shutdown on SIGINT/SIGTERM.
- Tests: journal append/replay round-trip, torn-tail tolerance + truncate
  + resume, CRC corruption stops replay, append-before-replay refused;
  post → restart → balances/idempotency/sequence preserved, torn-tail
  recovery, journal failure leaves state unchanged; money parse/format
  round-trips across exponents and bad-input rejection. Full suite green
  under `go vet` and `go test ./... -race`, plus a manual smoke run:
  post 25.00 EUR, restart the server, balance and duplicate detection
  survive.
- files: 14 in repo, race-detector test suite green

## Day 3 — 2026-12-23: Postgres store, migrations, journal import

- `internal/pgstore`: Postgres-backed store over `database/sql`,
  driver-agnostic (stdlib only; pgx registers behind the `pgxdriver`
  build tag, so the default build and test suite need no network).
  Schema in embedded, checksummed up/down migrations: `accounts`,
  `transactions` (`UNIQUE(idempotency_key)`), append-only `entries`,
  maintained `account_balances`, and a deferred constraint trigger
  that refuses to commit an unbalanced transaction. Posting is one
  database transaction: lock touched accounts `FOR UPDATE` in ID
  order, `INSERT ... ON CONFLICT (idempotency_key) DO NOTHING
  RETURNING id` for exactly-once retries, one multi-row entries
  insert, net balance deltas, commit. Entries are the source of
  truth; `VerifyBalance` folds them against the maintained cache.
  SQLSTATEs map to ledger/store errors without parsing messages.
- Journal import: validates the Day 2 journal as a sequence (same
  checks as crash recovery), then imports idempotently preserving
  transaction IDs/timestamps; dry-run mode writes nothing; a torn
  tail is reported and its acknowledged prefix imported.
- Tools: `cmd/payledger-migrate` (list/status/apply/roll back) and
  `cmd/payledger-import-journal`. `cmd/payledger` serves from
  Postgres when `PAYLEDGER_DATABASE_URL` is set (schema checked at
  startup, never auto-migrated, never silently falls back to the
  journal); the journal default is unchanged. See
  `docs/adr/0002-postgres-store.md` and `docs/postgres.md`.
- Tests: validation incl. int64-overflow-safe zero-sum, SQL
  generation/lock ordering/idempotency clauses, migration
  parsing/planning/checksum-drift, SQLSTATE mapping, journal-import
  dry-run/idempotency/torn-tail against a fake target and a real
  journal file, store-selection wiring. Full suite green under
  `go vet` and `go test ./... -race`, plus a smoke run (journal
  server → import dry-run counts match; Postgres URL without a
  driver fails fast with instructions).
- Honest limit: no Postgres server was available in this
  environment, so no live-Postgres result is claimed. The live
  integration test (migrate up/down/up, post, duplicate, balance
  verification, journal import) is gated on
  `PAYLEDGER_TEST_DATABASE_URL` and skips cleanly without it; it
  must run against a disposable database before real money trusts
  this store (Day 18 Compose will make that one command).
- files: 39 in repo (25 new today), race-detector test suite green

## Day 4 — 2026-12-24: transactional outbox + relay

- Migration `0003_outbox`: `outbox_events` (monotonic `seq`, versioned
  JSONB payload, `UNIQUE(dedupe_key)` per ledger fact, claim lease
  columns, attempts/backoff/dead-letter state, partial claim index).
- `internal/outbox`: event types and payloads (`account_opened`,
  `transaction_posted` with the full balanced entry set; the client
  idempotency key is not broadcast), envelope for consumers,
  exponential backoff with jitter, log and HTTP publishers, and the
  relay: claim under lease, deliver in seq order, settle
  lease-guarded, retry or dead-letter after max attempts, one poison
  event never blocks the batch.
- `internal/pgstore`: posting and account-opening enqueue their event
  inside the same database transaction as entries/balances — event
  exists iff the ledger change commits. Idempotent retries, failed
  postings and journal import enqueue nothing (imported history is
  not re-announced). Claim uses `FOR UPDATE SKIP LOCKED` so many
  relays partition the queue; expired leases are reclaimable.
  Operator surface: stats (pending/leased/published/dead, oldest
  pending), dead-letter listing, explicit requeue.
- `cmd/payledger-outbox-relay`: relay daemon (log/HTTP publisher),
  `-once`, `-stats`, `-dead-letters`, `-requeue`. Requires
  `PAYLEDGER_DATABASE_URL` and a migrated schema; never migrates
  itself.
- Honest limits: delivery is at-least-once (consumers deduplicate on
  event ID) and ordering is per-relay, not global — see
  `docs/adr/0003-transactional-outbox.md`. Journal/in-memory mode has
  no outbox and produces no events; stated in `docs/outbox.md`, not
  papered over. No Postgres server was available in this
  environment, so no live-Postgres result is claimed: the gated
  integration test now covers enqueue/no-event cases, two-owner
  claim leasing, settle, dead-letter and requeue, and must run
  against a disposable database before consumers trust these events.
- Tests: event/payload/envelope construction, backoff doubling/cap/
  jitter, relay ordering, failure→backoff→dead-letter, lease-lost,
  publishers incl. HTTP non-2xx, relay CLI validation, claim/settle
  SQL clauses. Full suite green under `go vet` and
  `go test ./... -race`.
- files: 55 in repo (16 new today), race-detector test suite green

## Day 5 — 2026-12-25: holds / authorisations (two-phase payments)

- `internal/ledger` (`holds.go`): reserve → capture or release.
  A hold names source, destination (fixed at reserve, like a card
  auth), amount, currency, state (`active/captured/released/
  expired`), reserve/capture idempotency keys, creation/expiry/
  settlement times and the capture transaction link. Available
  balance = posted − active unexpired holds; reserve checks
  available, capture posts a real balanced transaction (partial
  capture allowed, remainder released immediately, no second
  capture), release frees funds, expiry is lazy-on-touch plus an
  `ExpireHolds` sweep with an injectable clock. Direct postings
  may still overdraw hold-free accounts but cannot spend reserved
  funds. Retries return the original hold/transaction; settling a
  settled hold the other way conflicts.
- Journal: one record per transition (`hold_reserved/captured/
  released/expired`); the capture record carries the balanced
  entries, so recovery restores transition and money movement
  atomically — active holds still reserve after restart, capture
  retries still deduplicate, expired holds stay expired.
- Postgres: migration `0004_holds` (state-consistency CHECKs,
  UNIQUE reserve/capture keys, partial active/expiry indexes) and
  `internal/pgstore/holds.go` with the same semantics: account
  rows locked in ID order, then the hold row; available checked
  under lock; capture's transaction, hold settlement and outbox
  events (`hold_*`, plus `transaction_posted`) commit together.
  Live postings gained the held-funds guard. Journal import now
  carries holds across (IDs/timestamps preserved, no events,
  sequence-validated in `PlanImport`).
- API: `POST /v1/holds`, `POST /v1/holds/{id}/capture`,
  `POST /v1/holds/{id}/release`, `GET /v1/holds/{id}`, and the
  balance endpoint now returns posted/held/available
  (`balance_minor` kept as the posted alias). Handlers extracted
  to `cmd/payledger/handlers.go` with proper JSON errors and
  404/409/422 mapping. See `docs/holds.md`, ADR 0004.
- Tests: lifecycle, partial capture, release idempotency, expiry
  lazy + sweep, available maths, over-reserve/over-capture,
  double-settle conflicts, capture-key reuse, posting guard, 50
  concurrent reservations never over-reserving, journal recovery
  and journal-failure atomicity, record round-trips, outbox hold
  payloads, hold SQL clauses, migration shape, hold journal
  import, HTTP flow end to end. Full suite green under `go vet`
  and `go test ./... -race`.
- Honest limit: no Postgres server was available in this
  environment, so no live-Postgres result is claimed. The gated
  integration test now covers the hold lifecycle, posting guard,
  expiry sweep and hold outbox counts against a disposable
  database (`PAYLEDGER_TEST_DATABASE_URL`); it must run before
  real money trusts Postgres holds.
- files: 68 in repo (13 new today), race-detector test suite green

## Day 6 — 2026-12-27: refunds and reversals

- `internal/ledger` (`reversals.go`): a refund posts a new balanced
  reversing transaction linked to the original (`Reversal`: original
  ID, reversing transaction ID, amount, reason, idempotency key) —
  the original is never edited. Partial refunds accumulate against
  a cumulative cap: the sum can never exceed what the original
  moved (entries netted per account, positive nets summed), checked
  under the ledger mutex so 50 concurrent refunds of 300 against
  10000 land exactly 33. Amount 0 refunds everything that remains.
  Partial refunds are defined only for simple two-account transfers
  (a hold capture qualifies; split entries between the same two
  accounts aggregate); a multi-account original (split payout,
  payment plus fee) reverses in full only, mirroring every entry —
  no invented proportional rounding. A reversal cannot itself be
  reversed (undo a mistaken refund with a new payment); a capture
  transaction refunds like any other, hold stays captured. Same key
  + same parameters returns the original reversal; same key with
  different parameters conflicts. The held-funds guard applies: a
  refund cannot spend reserved funds. See
  `docs/refunds-and-reversals.md`, ADR 0005.
- Journal: one `transaction_reversed` record per refund carrying
  link, resolved amount, reason, full-remaining flag and the
  balanced reversing entries, so recovery restores link, money
  movement and cumulative refunded total atomically — and re-checks
  them: an over-refunding, reverse-of-reversal or
  entries-not-the-mirror record fails recovery loudly.
- Postgres: migration `0005_reversals` (link table, UNIQUE
  idempotency key and reversing transaction, reason bound, and a
  `BEFORE INSERT` trigger that locks the original row and refuses
  over-refunds, reverse-of-reversal and currency mismatch even from
  hand-written SQL) and `internal/pgstore/reversals.go` with the
  same semantics: account rows locked in ID order, then the
  original transaction row; cumulative total read under lock;
  reversing transaction, entries, balances, link row and outbox
  events (`transaction_posted` + `transaction_reversed` with
  amount, reason and refund position) commit together. Journal
  import now carries reversals across (IDs/timestamps preserved, no
  events, sequence-validated in `PlanImport`).
- API: `POST /v1/transactions/{id}/reversals`,
  `GET /v1/transactions/{id}` (refund position + refunds against
  it, or the reversal link for a reversing transaction) and
  `GET /v1/reversals/{id}`, with 404/409/422 mapping (unknown,
  key-reuse/reverse-of-reversal, over-refund/partial-of-a-split).
- Tests: full mirroring, partial accumulation to the cap,
  over-refund (single/cumulative/after-full), idempotent retry and
  key conflicts, reverse-of-reversal, unknown transaction,
  multi-entry full-only, aggregated-transfer partials,
  net-per-account refundable amount, capture refund, held-funds
  guard, validation, 50 concurrent refunds under the race detector,
  journal recovery + journal-failure atomicity + corrupt-record
  rejection, record round-trip, outbox payload, reversal SQL
  clauses, migration shape, reversal journal import, HTTP flow end
  to end. Full suite green under `go vet` and
  `go test ./... -race`.
- Honest limit: no Postgres server was available in this
  environment, so no live-Postgres result is claimed. The gated
  integration test now covers partial/full-remaining refunds of a
  capture, retry/conflict/over-refund/reverse-of-reversal refusal,
  refund-position reads, refund outbox counts and reversal journal
  import against a disposable database
  (`PAYLEDGER_TEST_DATABASE_URL`); it must run before real money
  trusts Postgres refunds.
- files: 81 in repo (13 new today), race-detector test suite green
