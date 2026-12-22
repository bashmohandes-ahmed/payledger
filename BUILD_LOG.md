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
