# Refunds and reversals

Refunds (Day 6) are first-class reversing entries: the original
transaction is never edited, and refunding posts a new balanced
transaction linked back to it. Design rationale:
[ADR 0005](adr/0005-refunds-and-reversals.md).

## Concepts

- A **reversal** links a reversing transaction to the original it
  refunds, with the refunded amount and an optional reason.
- The **refundable amount** of a transaction is what it moved:
  entries netted per account, positive nets summed. Partial
  refunds accumulate against it and can never sum past it —
  checked under the same locks as the money movement, so
  concurrent refunds cannot race past the cap.
- **Partial refunds** are defined for simple two-account transfers
  (one payer, one payee — a hold capture qualifies). The reversing
  entries are the scaled pair, payee → payer. A multi-account
  original (split payout, payment plus fee) reverses **in full
  only**, mirroring every original entry; a partial is refused
  with `422` rather than rounded into existence. Post a partial
  refund of a split as its own transaction.
- Omitting `amount_minor` (or `0`) refunds **everything that
  remains** of the original.
- A **reversal cannot itself be reversed** (`409`). To undo a
  mistaken refund, post a new payment; to refund more, reverse the
  original further while any of it remains.
- A refund debits the original payee and respects **held funds**:
  it cannot spend what an active hold reserved on that account
  (`422`). With nothing held, the payee may go negative — the
  ledger records the obligation.

## API

Amounts are integer minor units. Refunds take an idempotency key:
retrying with the same key and parameters returns the original
reversal with `"duplicate": true`; the same key with different
parameters is `409`. Unknown transaction/reversal is `404`;
over-refund and partial-of-a-split are `422`.

```bash
# alice paid bob 40.00 (tx_...); refund 15.00 of it
curl -XPOST localhost:8080/v1/transactions/tx_.../reversals -d '{
  "idempotency_key":"refund-1","amount_minor":1500,
  "reason":"item returned"}'
# -> 201 {"id":"rev_...","original_transaction_id":"tx_...",
#         "transaction_id":"tx_...","amount_minor":1500,
#         "original_amount_minor":4000,"refunded_amount_minor":1500,
#         "remaining_refundable_minor":2500,...}

# refund the rest by omitting the amount
curl -XPOST localhost:8080/v1/transactions/tx_.../reversals -d '{
  "idempotency_key":"refund-2"}'
# -> 201 {... "amount_minor":2500,"remaining_refundable_minor":0}

# the original's refund position, and its refunds in order
curl localhost:8080/v1/transactions/tx_...
# -> {"id":"tx_...","is_reversal":false,"refunded_amount_minor":4000,
#     "remaining_refundable_minor":0,"reversals":[{...},{...}],...}

# one reversal, with the original's current position
curl localhost:8080/v1/reversals/rev_...
```

`GET /v1/transactions/{id}` on a reversing transaction returns
`"is_reversal": true` with `reversal_id` and
`reversal_of_transaction_id` naming what it refunds.

## Stores

Both stores implement identical semantics and errors:

- **Journal (default)** — one `transaction_reversed` record per
  refund carrying the link, the balanced reversing entries and the
  amount, fsynced before acknowledgement and replayed on startup.
  Recovery re-checks the cap and the link, so refunded totals and
  retry recognition survive a restart exactly.
- **Postgres** — migration `0005_reversals` (run
  `payledger-migrate`); account rows lock in ID order, then the
  original transaction row, and the cumulative total is read under
  those locks. A database trigger re-checks the cap at insert, so
  even hand-written SQL cannot over-refund or reverse a reversal.
  Each refund enqueues `transaction_posted` (the money movement)
  and `transaction_reversed` (the link, amount, reason and refund
  position) in the same database transaction; see
  [docs/outbox.md](outbox.md). Journal import carries reversals
  into Postgres preserving IDs and timestamps, emitting no events.

## Limits, stated plainly

- No partial refund of a multi-account original (see above).
- No reversing a reversal; a mistaken refund is corrected by a new
  payment.
- A refund can take the payee's posted balance negative when no
  hold reserves the funds; refusing on balance is a limits/policy
  decision (Day 11), not ledger-core behaviour.
- The reason is free text up to 500 characters and is broadcast to
  outbox consumers in Postgres mode — never put secrets in it.
- Live-Postgres behaviour is covered by the gated integration test
  (`PAYLEDGER_TEST_DATABASE_URL`), not yet run in this environment —
  see ADR 0005.
