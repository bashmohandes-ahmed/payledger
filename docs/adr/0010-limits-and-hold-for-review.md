# ADR 0010: Three outcomes — allow, hold for review, deny

Date: 2026-12-31 · Status: accepted

## Context

Day 11 adds per-account velocity limits and fraud checks. The
naive shape is binary: a payment is allowed or denied. In real
payment systems the interesting cases are neither clearly good
nor clearly bad — a large payment from a normally small account
is exactly what review queues exist for.

## Decision

Evaluation returns Allow, Hold or Deny. Holds enter a review
queue with a TTL; approval releases the payment to post,
rejection or expiry kills it and releases its velocity
reservation. Velocity is a sliding window over recorded
(allowed + held) attempts in count and amount; velocity-denied
attempts are not recorded. Evaluation is idempotent per key and
takes caller-supplied time.

## Why

- Binary limits force a choice between blocking good customers
  and waving fraud through; a hold defers that choice to a human
  with context, without losing the payment.
- Counting held attempts as exposure closes the obvious bypass:
  flooding the review queue to drain the account past the cap.
- Not recording velocity-denied attempts keeps a retry storm
  from extending its own lockout window indefinitely.

## Consequences

- Someone must work the queue; TTL expiry is the safety valve,
  and expired holds release their reservation automatically.
- State is in-memory today. Durable velocity/review storage is
  future work and is not claimed; a restart resets windows,
  which callers must know before relying on this in production.
