# Holds / authorisations

Two-phase payments (Day 5): reserve funds without moving them, then
capture all or part of the reservation — or release it. Design
rationale: [ADR 0004](adr/0004-holds.md).

## Concepts

- **Posted balance** — money that has actually moved.
- **Held** — sum of active, unexpired holds on the account.
- **Available** — `posted − held`: what can still be reserved or
  spent. Reservations check available, so the same money cannot be
  promised twice, and a direct posting that would spend reserved
  funds is refused.
- A hold names its **destination at reserve time**; capture pays
  exactly that account, in the accounts' shared currency.
- **Partial capture releases the remainder.** One capture settles
  the hold (`active → captured | released | expired`, exactly
  once). Reserve again for a further authorisation.
- **Expiry**: optional `expires_at` (RFC 3339, must be in the
  future). Due holds stop reserving funds at the expiry instant;
  the `expired` state materialises when the account is next touched
  or when an operator runs the sweep (`ExpireHolds` in Go; there is
  no HTTP sweep endpoint yet).

## API

Amounts are integer minor units. Reserve and capture take
idempotency keys: retrying with the same key returns the original
result with `"duplicate": true`. Settling a hold that already
settled the other way is `409`; insufficient available is `422`;
unknown account/hold is `404`.

```bash
# alice has 100.00 EUR posted; reserve 40.00 for bob (the merchant)
curl -XPOST localhost:8080/v1/holds -d '{
  "idempotency_key":"auth-1","account":"alice","destination":"bob",
  "amount_minor":4000,"expires_at":"2026-12-26T12:00:00Z"}'
# -> 201 {"id":"hold_...","state":"active","amount_minor":4000,...}

curl localhost:8080/v1/accounts/alice/balance
# -> {"posted_minor":10000,"held_minor":4000,"available_minor":6000,...}

# capture 15.00 of the 40.00; the other 25.00 is released
curl -XPOST localhost:8080/v1/holds/hold_.../capture -d '{
  "idempotency_key":"cap-1","amount_minor":1500}'
# -> 201 {"state":"captured","captured_amount_minor":1500,
#         "capture_transaction_id":"tx_...",...}

# or release without moving money (safe to repeat)
curl -XPOST localhost:8080/v1/holds/hold_.../release

curl localhost:8080/v1/holds/hold_...
```

Omitting `amount_minor` on capture captures the full held amount.

## Stores

Both stores implement identical semantics and errors:

- **Journal (default)** — one journal record per transition
  (`hold_reserved`, `hold_captured` carrying the balanced capture
  entries, `hold_released`, `hold_expired`), fsynced before
  acknowledgement, replayed on startup. Active holds still reserve
  after a restart; captured holds still recognise capture retries.
- **Postgres** — migration `0004_holds` (run `payledger-migrate`);
  account rows lock in ID order, then the hold row; capture posts
  its transaction and settles the hold in one database transaction.
  `hold_reserved/captured/released/expired` events join the
  transactional outbox in that same transaction (capture also emits
  `transaction_posted`); see [docs/outbox.md](outbox.md). Journal
  import carries holds into Postgres preserving IDs and timestamps,
  emitting no events.

## Limits, stated plainly

- No incremental/multiple captures against one hold.
- No reserving against credit: available must cover the hold.
- `hold_expired` events can lag the expiry instant until the
  account is touched or a sweep runs; `expires_at` is the effective
  time.
- Live-Postgres behaviour is covered by the gated integration test
  (`PAYLEDGER_TEST_DATABASE_URL`), not yet run in this environment —
  see ADR 0004.
