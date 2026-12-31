# Limits and fraud checks (Day 11)

`internal/limits` evaluates a payment against per-account rules
before money moves, and returns one of three outcomes:

- **Allow** — post now.
- **Hold for review** — park it in a review queue with a TTL;
  approve releases it to post, reject (or expiry) kills it.
- **Deny** — never posts, with a stable machine-readable reason.

## Rules

Per account, all optional, zero disables a check:

| Rule | Meaning |
|---|---|
| `MaxSingleMinor` | Hard cap on one payment (deny above) |
| `HoldAboveMinor` | Hold at or above this amount for review |
| `Window` + `MaxCount` | Sliding-window velocity: max recorded attempts |
| `Window` + `MaxAmountMinor` | Sliding-window velocity: max recorded amount |
| `ReviewTTL` | How long a hold stays actionable (default 24h) |

Deny rules run before the hold rule: a payment over the hard cap
is denied, never merely held. A hold threshold above the hard cap
is rejected as a configuration error, because it could never fire.

## Semantics worth knowing

- **Held attempts count toward velocity** until rejected or
  expired — a held payment is still exposure. Rejection and
  expiry release the reservation; approval keeps it, because the
  money is going out.
- **Velocity-denied attempts are not recorded**, so a retry storm
  cannot keep an account's window full after the original attempts
  age out.
- **The window is `(at − Window, at]`**: an attempt exactly one
  window old no longer counts.
- **Idempotent evaluation**: the same key and parameters return
  the original decision (including the same review id) and record
  nothing twice; the same key with different parameters is
  `ErrKeyReused`, mirroring the ledger's fee/FX behaviour.
- **Caller-supplied time**: the engine never reads the wall
  clock, so every decision replays exactly.
- **Overflow-safe**: window sums are capped against the limit
  instead of added blindly; a near-`MaxInt64` attempt cannot wrap
  the total negative and slip under the cap.
- **No rule, no limit**: accounts without a rule are allowed and
  unrecorded. Limits are opt-in; the ledger's own guards are not.

## Honest limits

In-memory only: velocity history and the review queue do not
survive a restart, and there is no journal or Postgres wiring yet,
so no durability is claimed. Rules are explicit thresholds, not a
fraud model — no scoring, device signals or ML. The package moves
no money: on Allow (or approved Hold) the caller posts through the
ledger as usual. HTTP exposure belongs with Day 12's OpenAPI
contract.
