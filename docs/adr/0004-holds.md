# ADR 0004: Holds — reserve against available, capture as a posting

Date: 2026-12-25
Status: accepted

## Context

A payment is rarely one step. A card authorisation, a marketplace
order, a hotel booking: first the money is earmarked so it cannot be
spent twice, later it is captured (maybe partially, maybe never).
Modelling that as an immediate posting plus a refund gets the
balances wrong in between and invents money movement that never
happened. Holds are the two-phase primitive: reserve, then capture
or release.

The design questions that matter: what balance does a reservation
check, what does capture actually do, what happens to the
uncaptured remainder, and how do retries and expiry behave.

## Decision

- **Available balance is the reservation currency.**
  `available = posted − sum(active, unexpired holds)`. Reserve
  checks available, not posted, so two holds cannot promise the
  same money. Posted balance only moves when money actually moves.
  The balance API returns all three numbers (`posted_minor`,
  `held_minor`, `available_minor`; `balance_minor` remains as the
  Day 1 alias for posted).
- **A hold names its destination at reserve time**, like a card
  authorisation names the merchant. Capture cannot be redirected to
  a different payee than the funds were reserved for. Source and
  destination must share a currency; FX stays an explicit step
  (Day 10).
- **Capture posts a real balanced transaction** (source →
  destination) in the same journal record / database transaction as
  the hold's state transition, linked by `capture_transaction_id`.
  There is no separate "hold money" universe: statements,
  reconciliation and outbox consumers see an ordinary posting.
- **Partial capture releases the remainder.** One capture settles
  the hold; there is no second capture against it. This matches
  card authorisations (the uncaptured part falls away) and keeps
  the state machine to four states — `active`, `captured`,
  `released`, `expired` — settling exactly once. A merchant who
  needs incremental captures reserves again.
- **Direct postings cannot spend reserved funds.** `Post` still
  allows overdrawing an account with no active holds (that is how
  external funding accounts work, Day 1 semantics), but a posting
  that would take posted below the active-hold total is refused
  with `ErrInsufficientAvailable`. Otherwise a capture could be
  honoured against money already spent elsewhere.
- **Idempotency per phase.** Reserve and capture each take a client
  key; retries return the original hold / capture transaction with
  `duplicate=true`. Capturing a settled hold with a different key,
  or releasing a captured/expired hold, is a 409 conflict
  (`ErrHoldNotActive`), not a silent no-op. Releasing an already
  released hold is the one repeatable transition. A capture key
  used on a different hold is refused (`ErrCaptureKeyReused`).
- **Expiry is lazy plus sweep.** A hold may carry `expires_at`.
  Available-balance maths excludes due holds from the expiry
  instant; any operation touching the account materialises due
  holds as `expired` (journaled / outboxed like every transition),
  and `ExpireHolds` sweeps the rest for operators. No background
  goroutine owns state, so crash recovery and tests stay
  deterministic, and a hold that expired before shutdown does not
  resurrect as active after restart.
- **Same semantics in both stores.** Journal mode writes one record
  per transition (`hold_reserved/captured/released/expired`); the
  capture record carries the balanced entries, so recovery sees
  transition and money movement atomically. Postgres mode
  (migration `0004_holds`) locks account rows in ID order, then the
  hold row — the same order postings use — checks available under
  those locks, and enqueues `hold_*` outbox events (plus
  `transaction_posted` for capture) in the settling transaction.
  Schema CHECKs enforce state consistency (captured ⇒ positive
  captured amount + capture transaction + settled time) so even
  hand-written SQL cannot create a half-settled hold. Journal
  import carries holds across, preserving IDs/timestamps and
  emitting no events, like imported postings.

## Verification, honestly

Verified under `go vet` and `go test ./... -race`: full and partial
capture, release, expiry (lazy and sweep, with an injected clock),
available-balance maths, over-reserve and over-capture refusal,
idempotent reserve/capture retries, double-settle conflicts,
capture-key reuse, direct postings blocked from held funds, 50
concurrent reservations never over-reserving, journal recovery of
active/captured/released/expired holds, journal-failure atomicity,
hold record round-trips, outbox hold payloads (no idempotency keys
leaked), hold SQL clauses, migration shape, journal import of holds
against a fake target, and the HTTP endpoints end to end.

Not verified: anything against a live Postgres — none was available
in this environment (same limit as Days 3–4). The gated integration
test now also covers reserve/retry/over-reserve, the posting guard,
partial capture and its retry/conflict, release idempotency, expiry
sweep and hold outbox counts; it must run against a disposable
database (`PAYLEDGER_TEST_DATABASE_URL`, see `docs/postgres.md`)
before real money trusts these holds. Day 18's Compose stack makes
that one command.

## Trade-offs

- **No incremental/multiple captures.** Deliberate (see above);
  incremental authorisation is a different product feature with its
  own expiry and liability rules.
- **No hold on a negative-available account, ever.** Reserve
  requires available ≥ amount, so credit lines / overdraft
  authorisations are not modelled; an account that may overdraw
  does so through direct postings, not holds. Limits and
  hold-for-review are Day 11.
- **Lazy expiry means state materialises on touch.** Balances are
  always correct, but a `hold_expired` event can arrive later than
  the expiry instant if nobody touches the account and no sweep
  runs. Consumers must treat `expires_at` as the effective time.
  A periodic sweeper is an operator choice (`ExpireHolds`), not
  hidden machinery.
- **Destination fixed at reserve.** Some flows authorise before the
  payee is known; they can reserve to a clearing account and post
  onward at capture time in their own logic. Keeping the payee in
  the hold makes the audit trail say who the money was held for.
