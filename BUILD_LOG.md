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

## Day 7 — 2026-12-28: API hardening (keys, request IDs, structured errors, rate limiting)

- `internal/apimiddleware` (new package, stdlib only): the HTTP
  front door, as composable middleware — request ID → security
  headers → API-key auth → per-key rate limit → handlers, so even
  401/429/routing refusals carry a request ID.
- API keys: `PAYLEDGER_API_KEYS="label:key,…"` (bare keys get
  `key-N` labels; rotation = add label, move clients, remove old).
  Only SHA-256 digests are stored, compared in constant time
  against every entry; key material never reaches logs, errors,
  config summaries or responses (parse errors name entry/label,
  not the entry). `Authorization: Bearer` or `X-API-Key`; both
  present and disagreeing is refused; missing/wrong/ambiguous all
  return the identical structured 401. Keys must be 16–512 chars.
- Fail-safe startup: no keys and no explicit
  `PAYLEDGER_ALLOW_UNAUTHENTICATED=1` refuses to start with
  instructions — a forgotten env var must never silently serve
  money movement unauthenticated. Dev opt-in logs a loud warning;
  configured keys always win over the opt-in. `GET /healthz`
  (new) stays open in every mode: liveness only, no key, no rate
  limit, no store/config detail.
- Request IDs: valid inbound `X-Request-ID` (8–128 chars of
  `[A-Za-z0-9._-]`) honoured, malformed replaced with generated
  `req_<128-bit hex>` — never reflected into logs. Echoed on
  every response and embedded as `request_id` in error bodies.
- Structured errors everywhere: `{"error":{"code","message",
  "request_id"}}`, replacing the Day 1–6 flat string shape
  (deliberate pre-1.0 break). Every ledger sentinel maps to a
  stable code (`unknown_account`, `insufficient_available_balance`,
  …) with the sentinel's own message — wrapped detail stripped.
  Malformed JSON 400 `invalid_json`, missing fields 422
  `validation_failed`, unknown route 404 `not_found`, wrong
  method 405 + `Allow`, body over 1 MiB 413, unrecognised
  failures a generic 500 `internal_error` with the real error
  logged against the request ID (previously: 422 with raw text).
- Rate limiting: per-key-label token bucket
  (`PAYLEDGER_RATE_LIMIT_RPS`, default 100, `0` disables;
  `PAYLEDGER_RATE_LIMIT_BURST`, default ceil(RPS)), 429 +
  `Retry-After`, `X-RateLimit-Limit/Remaining/Reset` on allowed
  responses; per-IP fallback in unauthenticated dev mode
  (`X-Forwarded-For` never trusted). Server read/write/idle
  timeouts and header/body bounds added. See
  `docs/api-hardening.md`, ADR 0006.
- Tests: key parsing/auth outcomes incl. no-leak error strings,
  request-ID honour/replace/uniqueness, bucket burst/refill/cap/
  isolation and exactly-burst-many under 200-way concurrency,
  config fail-safe/dev/keys-win/invalid values, assembled chain,
  end-to-end handler errors (401/400/404/405/409/413/422 shapes,
  500 non-leakage). Full suite green under `go vet` and
  `go test ./... -race`, plus a smoke run of the real binary:
  startup refusal without keys, health open, structured 401,
  keyed 201 with honoured request ID, burst exhaustion → 429
  with `Retry-After`, key absent from the server log.
- Honest limits: rate-limit state is in-memory per process
  (N replicas ⇒ N× effective limit; shared limiter belongs with
  Day 25 multi-tenancy), keys have no scopes yet (any valid key
  calls every endpoint), unauthenticated floods are the reverse
  proxy's problem, TLS is terminated in front (bearer keys over
  cleartext are given away), and no Postgres server was available
  in this environment, so no live-Postgres result is claimed
  (middleware is store-agnostic; gated integration test
  unchanged, `PAYLEDGER_TEST_DATABASE_URL`).
- files: 96 in repo (15 new today), race-detector test suite green

## Day 8 — 2026-12-29: webhooks (delivery engine, retry, delivery log)

- Signing core landed the evening of 2026-12-28 (`sign.go` +
  tests, `docs/webhooks.md`, `examples/webhook-receiver`):
  HMAC-SHA256 over `"<timestamp>.<payload>"`,
  `PayLedger-Signature: t=…,v1=…`, 5-minute replay window,
  multi-signature headers for secret rotation. Today completes
  Day 8 with delivery; signing was not redone.
- Endpoints (`internal/webhook/endpoint.go`): URL, resolved secret
  bytes in memory plus optional `SecretRef` naming where it lives
  in a secret manager, event-type filter (empty = all types,
  unknown type names rejected at registration so typos fail
  loudly), enabled flag. HTTPS required; plain HTTP only for
  loopback development receivers; URL userinfo/fragments refused;
  validation errors never echo the URL. `String`/`GoString`
  redact the secret.
- Delivery log (`delivery.go`, `store.go`): one record per
  (endpoint, event) — status `pending`/`failed`/`delivered`/`dead`,
  completed attempts, next attempt time, last status code/error,
  timestamps; queryable by endpoint, event or status. The log
  never holds the secret, response body or endpoint URL. Store
  interface + thread-safe in-memory implementation: registration
  (generated IDs, duplicate ID refused, slices never shared),
  enqueue (duplicate pair refused, so fan-out is safely
  repeatable), claim-due partitioning so concurrent dispatchers
  cannot attempt one delivery twice, outcome recording with
  terminal-state protection, claim release, enable/disable.
- Dispatcher (`dispatcher.go`): `Enqueue` fans an outbox event out
  to enabled subscribed endpoints; `ProcessDue` claims and
  attempts due deliveries; `Dispatch` is both. Each attempt POSTs
  `outbox.MarshalEnvelope` signed at send time with the existing
  `Sign`, plus event ID/type and delivery ID headers; envelope
  attempt number increments per redelivery. Classification: 2xx
  delivered; 429/5xx/network retryable on the outbox backoff
  schedule (1s doubling, 5m cap, ±20% jitter), `Retry-After`
  honoured as a floor and capped at 1h; other 4xx and 3xx dead
  immediately (receiver refused or is misconfigured — identical
  bytes cannot change the answer; redirects are not followed, so
  a signed payload never goes to an unregistered host). Default
  budget 8 attempts, then dead; 10s per-attempt timeout; endpoint
  disabled after enqueue defers without consuming attempts and
  resumes on re-enable. Injected clock and HTTP client.
- Postgres: migration `0006_webhooks` (`webhook_endpoints`,
  `webhook_deliveries`) matching the Go model — `secret_ref` only,
  never the secret; `UNIQUE (endpoint_id, event_id)`; status and
  delivered-at CHECKs; partial claim index; per-endpoint/per-event
  log indexes; `ON DELETE RESTRICT` so the audit log and owed
  deliveries cannot be erased by deleting an endpoint or pruning
  the outbox. Shape pinned in `migrations_test.go`. See
  `docs/webhooks.md`, ADR 0007.
- Tests: endpoint validation/filter/redaction, delivery
  transitions and validation, store registration/claim/log
  filters plus concurrent claim partitioning, dispatcher against
  `httptest` receivers with an injected clock (receiver-side
  signature verification, repeat-dispatch idempotency, filter +
  disabled skipping, 500-then-success at the exact backoff time,
  permanent 400/401/404/422, redirect not followed, 429
  `Retry-After` honoured/capped, HTTP-date `Retry-After`,
  max-attempts exhaustion, network-error retry with secret and
  URL token absent from the log, disable-defer-resume, concurrent
  dispatchers delivering exactly once each, context cancelled
  mid-batch neither losing the in-flight outcome nor wedging
  unattempted claims). Full suite green
  under `go vet` and `go test ./... -race`.
- Honest limits: the store is in-memory only — registrations and
  the delivery log do not survive a restart. Migration 0006
  defines the tables, but pgstore wiring of the webhook store is
  not built yet (it needs claim leases and secret resolution), so
  Postgres-backed delivery does not work today and the migration
  SQL has not run against a live Postgres (none available in this
  environment, same limit as Days 3–7). No HTTP API for endpoint
  management yet (belongs with multi-tenancy, Day 25), attempts
  within one batch are sequential, and there is no endpoint
  auto-disable or dead-delivery requeue yet.
- files: 111 in repo (11 new today: 8 webhook source/test files,
  migration 0006 up/down, ADR 0007; 100 before today — 96 at
  Day 7 plus the 4 signing files), race-detector test suite green

## Day 9 — 2026-12-30: fees (explicit entries, never hidden adjustments)

- Model: payer on top. `Ledger.PostWithFee` posts one balanced
  transaction — payer debited principal+fee, payee credited the
  full principal, fee account credited the fee as its own visible
  entry. Split-from-amount (payee shorted by the fee) is not a
  flag; callers who want that shape post it with `Post`. A zero
  fee posts exactly the two principal entries (no zero-amount fee
  line) while the `FeeCharge` records `Fee == 0` explicitly.
- Rules (`internal/ledger/fees.go`): currency-scoped `FeeRule` —
  basis points (0..10000; over 100% refused as a configuration
  error) and/or fixed minor units, optional min/max clamps
  (0 = no clamp, inverted clamps rejected), explicit rounding for
  the percentage part (`half_up` default, `floor`, `ceil`).
  Integer arithmetic only (`math/big` for the product, so a
  principal near `math.MaxInt64` cannot overflow before division);
  clamps apply after summing and a maximum clamp before the int64
  range check; fee or principal+fee overflow is refused, never
  wrapped. `CalculateFee` is the exported pure quote, same code
  as the charge.
- Safety: payer/payee/fee account must be three distinct accounts
  (fee account = payer would net the fee away — the hidden
  adjustment this day exists to prevent), fee account must exist
  and match the rule currency even for a zero fee. Idempotency
  mirrors reversals: same key + same parameters returns the
  original charge, different parameters is `ErrFeeKeyReused`,
  transaction key namespaced `fee:<key>`. Held-funds guard
  applies to the payer's total debit; full reversal mirrors the
  fee entry (partial reversal of a three-account original refused,
  Day 6 rules unchanged).
- Durability: one `transaction_with_fee` journal record carries
  charge + rule snapshot + entries, fsynced before balances move;
  recovery recomputes the fee from the snapshot and rejects
  records that do not match, including the hidden-fee shape.
  `store.Record` gained the fee fields and a mirrored `FeeRule`.
- Tests: bps/fixed maths, rounding boundaries (below/at/above
  half, tiny fractions, ceil on exact divisions), clamps
  (min lifting a zero fee, min=max), validation, overflow at the
  top of int64, explicit-entry conservation, zero-fee shape,
  idempotent retry never double-charging, key-reuse conflicts,
  unknown/wrong-currency/same-account, namespace collision,
  holds guard, full-reversal mirroring, concurrent conservation,
  journal recovery + tampered-record rejection + journal-failure
  atomicity. Full suite green under `go vet` and
  `go test ./... -race`.
- Honest limits: journal/in-memory mode only. No HTTP endpoint
  (belongs with Day 12's OpenAPI contract) and no Postgres
  implementation — no fee table or migration was added for schema
  nothing writes, the journal importer refuses journals containing
  fee records rather than dropping them, and no live Postgres was
  available to verify against (same limit as Days 3–8). No stored
  fee-schedule registry (rules are per-charge snapshots; schedules
  belong with Day 25 multi-tenancy), one fee per payment, no
  tiered rates or partial fee refunds. See `docs/fees.md`,
  ADR 0008.
- files: 116 in repo (5 new today: fees.go, fees_test.go,
  fees_persistence_test.go, docs/fees.md, ADR 0008; 111 at Day 8),
  race-detector test suite green

## Day 10 — 2026-12-31: FX conversion (expiring quotes, clearing-account legs)

- Quotes (`internal/fx`): exact rational rates parsed digit by
  digit (`1.085` = 217/200, never a float), strict parsing,
  exact inverses, required source attribution, validity window
  `[issued, expires)` capped at 1 hour; conversion refuses
  expired/not-yet-valid quotes and same-currency pairs.
  Conversion arithmetic is exact (`big.Int`) across ISO 4217
  exponent differences (EUR→JPY, KWD→USD pinned in tests), with
  explicit half-up/floor/ceil rounding recorded on the result;
  zero results and int64 overflow are refused, never posted or
  wrapped.
- Ledger (`internal/ledger/fx.go`): `ConvertFX` posts two
  balanced single-currency legs through FX clearing accounts
  (payer −A / clearing-from +A; clearing-to −B / payee +B), so
  the platform FX position is visible balances and no transaction
  ever mixes currencies. Four distinct currency-matched accounts,
  held-funds guard on the payer debit, idempotency mirroring
  fees (retry returns the original even after quote expiry;
  different parameters are `ErrFXKeyReused`; leg keys namespaced
  `fx:<key>:from/:to`).
- Durability: one `transaction_with_fx` journal record carries
  the quote snapshot (rate as exact numerator/denominator), both
  amounts and both legs, fsynced before balances move; recovery
  recomputes the converted amount and rejects tampered amounts
  or legs. Quote expiry is live-path only; recovery re-checks
  quote shape/window.
- Tests: rate parsing/inverse exactness, exponent differences,
  rounding boundaries, zero/overflow refusal, expiry window
  edges, quote validation, two-leg conservation, idempotent
  retry after expiry, key-reuse conflicts, namespace collision,
  same/unknown/wrong-currency accounts, holds guard, concurrent
  conservation, journal recovery + tampered-record rejection.
  Full suite green under `go vet` and `go test ./... -race`
  (299 passing including subtests).
- Honest limits: journal/in-memory mode only — no HTTP endpoint,
  no Postgres FX tables (journal importer refuses FX journals
  rather than dropping records), no rate feed (caller supplies
  quotes), no spread/markup model (quote rate is the applied
  rate, exactly), no conversion-reversal helper yet. See
  `docs/fx.md`, ADR 0009.
- files: 123 in repo (7 new today: internal/fx/fx.go + test,
  ledger fx.go + 2 tests, docs/fx.md, ADR 0009; 116 at Day 9),
  race-detector test suite green

## Day 11 — 2026-12-31: limits and fraud checks (allow / hold / deny)

- Model: three outcomes, not two (`internal/limits`). Allow posts
  now, Deny never posts with a stable machine-readable reason,
  Hold parks the payment in a review queue with a TTL instead of
  forcing a choice between blocking a good customer and waving
  fraud through. Per-account rules, zero disables a check:
  single-transaction hard cap, hold-at-or-above threshold,
  sliding-window velocity in count and in amount. Deny beats
  hold; a hold threshold above the hard cap is a configuration
  error because it could never fire.
- Semantics: held attempts count toward velocity until rejected
  or expired (exposure is exposure — flooding the queue must not
  bypass the cap); rejection/expiry release the reservation,
  approval keeps it. Velocity-denied attempts are not recorded,
  so a retry storm cannot extend its own lockout. Window is
  `(at − Window, at]`. Evaluation is idempotent per key (retry
  returns the original decision and review id; different
  parameters are `ErrKeyReused`), time is caller-supplied so
  decisions replay exactly, and window sums are capped against
  the limit so near-`MaxInt64` amounts cannot wrap under it.
  One mutex serialises evaluation: exactly cap-many of 50
  concurrent payments pass a count cap of 10, pinned by test.
- Tests: cap boundaries (at/above), hold threshold and
  deny-beats-hold, sliding-window edges, amount cap exactness,
  overflow refusal, retry-storm non-extension, held-exposure
  counting, reject/approve reservation handling, review expiry,
  double-resolve and unknown-review errors, queue ordering and
  expiry sweep, idempotent retry without duplicate reviews,
  invalid rules/requests, currency mismatch, concurrency.
  Full suite green under `go vet` and `go test ./... -race`
  (315 passing including subtests, 16 new test functions).
- Honest limits: in-memory only — velocity history and the
  review queue do not survive a restart, no journal/Postgres
  wiring, so no durability is claimed. Explicit thresholds, not
  a fraud model: no scoring or device signals. The package moves
  no money; HTTP exposure belongs with Day 12's OpenAPI contract.
  See `docs/limits.md`, ADR 0010.
- files: 127 in repo (4 new today: internal/limits/limits.go +
  test, docs/limits.md, ADR 0010; 123 at Day 10),
  race-detector test suite green

## Day 12 — 2027-01-01: OpenAPI spec, generated reference, contract tests

- Spec: `api/openapi.yaml`, OpenAPI 3.1, 13 operations — every
  route that exists (health, spec, docs, accounts, balance,
  transactions, reversals, holds) with bearer API-key security,
  request/response schemas, idempotency semantics and stable
  error codes documented per operation. Fees, FX and limits are
  absent until they get HTTP endpoints, and the spec says so
  instead of documenting vapour.
- Serving: the spec is embedded (`internal/openapi`, go:embed)
  and served byte-for-byte at `GET /openapi.yaml`; `GET /docs`
  renders the reference from it server-side — no JavaScript, no
  external assets, warm dark palette, CSP allowing only its
  inline stylesheet. Both sit behind the same API-key auth as
  every non-health route; fail-closed stays the posture.
- Generated reference: `docs/api-reference.md` is produced by
  `cmd/payledger-apidocs` (`-check` for staleness) from a small
  dependency-free line parser over the spec's known shape. The
  committed file is compared byte-for-byte in tests, the
  canonical and embedded spec copies must stay identical, and
  every `$ref` must resolve — SDK generators downstream never
  meet a dangling reference.
- Contract tests drive every declared operation against the
  real handlers: observed status must be declared in the spec,
  required response fields must exist, every spec operation
  must have a contract call, and the structured error shape
  `{error:{code,message,request_id}}` with stable codes is
  pinned for 400/404/405/422. Adding a spec route without
  testing it — or documenting one the server lacks — fails the
  suite. Full suite green under `go vet` and
  `go test ./... -race` (324 passing including subtests,
  9 new test functions).
- Honest limits: the parser is not a general YAML/OpenAPI
  validator — it checks the structure this repo relies on and
  fails loudly on a reformat it cannot read; full schema
  validation arrives with the Day 13–15 SDK generators. The
  spec documents observed behaviour including compatibility
  quirks (`balance_minor` beside `posted_minor`). See
  `docs/openapi.md`, ADR 0011.
- files: 136 in repo (9 new today: api/openapi.yaml, embedded
  copy, internal/openapi ×2, cmd/payledger-apidocs,
  contract test, docs/api-reference.md, docs/openapi.md,
  ADR 0011; 127 at Day 11), race-detector test suite green

## Day 13 — 2027-01-02: Go client SDK with idempotent-retry helpers

- `sdk/payledger`: typed client for all 13 OpenAPI operations
  (health, accounts, transactions + `Transfer` helper, balances,
  holds reserve/capture/release/get, reversals, transaction
  reads), bearer-key auth, path escaping, capped response reads,
  integer minor units throughout. Runnable example in
  `examples/go-client`.
- Retry safety by construction: a request is retried only when
  replay cannot double-apply — GETs, mutations carrying an
  idempotency key (generated once per call when empty, reused
  across attempts), and server-idempotent hold release.
  `OpenAccount` is never retried (its replay error would hide
  whether the first call succeeded). Triggers: network errors,
  429, 502/503/504; domain 4xx and plain 500 return immediately.
  Exponential backoff with jitter, `Retry-After` wins (capped),
  context cancels sleeps. Errors are `*APIError` with the
  server's stable code + request id; `IsCode` for branching.
- Tests: 8 new SDK tests against httptest servers (same-key
  retry, generated-key stability, 422 not retried + code
  exposed, OpenAccount single attempt, Retry-After cap, context
  cancel, hold lifecycle + escaping, key uniqueness). Full
  suite green under `go vet` and `go test ./... -race`
  (332 passing including subtests, 324 at Day 12).
- Honest limits: hand-written against the spec (no codegen),
  only HTTP operations that exist (fees/FX/limits still have no
  endpoints), no SDK-imposed timeout — callers use context.
  See docs/go-sdk.md, ADR 0012.
