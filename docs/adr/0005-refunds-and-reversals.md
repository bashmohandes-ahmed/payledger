# ADR 0005: Refunds — reversing entries linked to the original, capped cumulatively

Date: 2026-12-27
Status: accepted

## Context

The journal has been append-only since Day 1 on a promise:
corrections are reversing entries, never edits. Refunds are where
that promise gets tested. A customer returns an item, a charge was
duplicated, a payout went to the wrong split — in every case the
original transaction stays exactly as posted, and a new balanced
transaction moves the money back, linked to the original so an
auditor can walk from either side to the other.

The design questions that matter: how much of a transaction can be
refunded in total, what a partial refund of a multi-entry
transaction even means, whether a refund can itself be refunded,
and how retries behave when the client cannot tell whether the
first attempt landed.

## Decision

- **A reversal is a transaction plus a link.** Refunding posts a
  new balanced transaction (the reversing transaction) and records
  a `Reversal`: its own ID, the original transaction ID, the
  reversing transaction ID, the refunded amount, the client's
  reason and idempotency key. Statements, balances and outbox
  consumers see ordinary money movement; the link is what makes it
  a refund rather than an unrelated payment in the other direction.
- **The cumulative cap is what the original moved.** Partial
  refunds accumulate against the original, and their sum can never
  exceed the original's refundable amount: entries netted per
  account, positive nets summed. Netting first matters — alice
  −200, bob +150, alice +50 moved 150 net, and capping at the 200
  of gross credits would let refunds invent money. The cap is
  checked under the same serialisation as the money movement (the
  ledger mutex in journal mode; account rows in ID order, then the
  original transaction row `FOR UPDATE`, in Postgres), and again by
  a `BEFORE INSERT` trigger in migration `0005_reversals`, so even
  hand-written SQL cannot over-refund. Fifty concurrent refunds of
  300 against a 10000 payment land exactly 33.
- **Partial refunds are defined only for simple transfers.**
  Exactly two accounts with non-zero nets — one payer, one payee; a
  hold capture qualifies, and so does a transfer split over
  several entries between the same two accounts. The reversing
  entries are the scaled pair, payee → payer. A multi-account
  original (a split payout, a payment plus a fee entry) reverses
  in full only, mirroring every original entry negated in its
  original order. Proportionally scaling a split would need a
  rounding rule for the odd cent and a policy for which recipient
  absorbs it; refusing the partial with
  `ErrPartialReversalUnsupported` and saying so beats inventing
  either. A caller who must refund part of a split posts that
  refund as its own transaction, where the amounts are explicit.
  The entry computation lives in one place
  (`ledger.ReversalEntriesFor`) and both stores call it, so journal
  and Postgres can never disagree about what a refund's entries
  are.
- **Amount 0 means "everything that remains"**, like capture's 0
  means the full hold. The request shape is recorded
  (`full_remaining`), so a retry asking for the remainder still
  matches after the remainder has been refunded, while a retry
  naming an explicit amount under the same key conflicts.
- **A reversal cannot itself be reversed.** Undoing a refund by
  reversing the reversal would make the cumulative cap meaningless
  (refund, un-refund, refund again). To take back a mistaken
  refund, post a new payment; to refund more, reverse the original
  further while any of it remains. A hold capture, by contrast, is
  an ordinary transaction and refunds like one — the hold stays
  captured, because the refund is separate money movement, not an
  un-capture.
- **Idempotency identifies one refund.** A retry with the same key
  and the same parameters (original, amount, reason) returns the
  original reversal with `duplicate=true`. The same key with
  different parameters is `ErrReversalKeyReused` (HTTP 409): one of
  the two requests is not what the client thinks it sent, and
  silently returning the first would hide that. The reversing
  transaction's own idempotency key is namespaced
  (`reversal:<client key>`), so it can never collide with a client
  posting key.
- **The held-funds guard applies.** A refund debits the original
  payee, so it may not spend funds an active hold has reserved on
  that account — the same rule direct postings follow. The payee's
  posted balance may still go negative when nothing is held: the
  ledger records obligations, it does not decide whether the
  merchant is good for them.
- **Same semantics in both stores.** Journal mode writes one
  `transaction_reversed` record carrying link, entries and cap
  accounting, so recovery restores all three atomically and
  re-checks them (an over-refunding or reverse-of-reversal record
  fails recovery loudly). Postgres mode (migration
  `0005_reversals`) commits reversing transaction, entries,
  balances, link row and both outbox events —
  `transaction_posted` for the money movement,
  `transaction_reversed` for the link, amount, reason and the
  original's refund position after this refund — in one database
  transaction. Journal import carries reversals across, preserving
  IDs and timestamps and emitting no events, like imported
  postings and holds. The reason is broadcast to outbox consumers
  because it is the audit text they reconcile against; the
  idempotency key is not, and clients must not put secrets in the
  reason.

## Verification, honestly

Verified under `go vet` and `go test ./... -race`: full reversal
mirroring, partial refunds accumulating to the cap, over-refund
refusal (single, cumulative, and after full refund), idempotent
retry and key-reuse conflicts (amount, reason, original,
full-remaining vs explicit), reverse-of-reversal and unknown
transaction refusal, multi-entry originals reversing in full only,
aggregated two-account partials, net-per-account refundable
amounts, refunding a hold capture, the held-funds guard, 50
concurrent refunds never passing the cap, journal recovery of
links/totals/retry recognition, journal-failure atomicity,
recovery rejecting corrupt reversal records, record round-trips,
outbox payload (no idempotency key leaked), reversal SQL clauses,
migration shape, journal import of reversals against a fake
target (including sequence validation), and the HTTP endpoints end
to end.

Not verified: anything against a live Postgres — none was
available in this environment (same limit as Days 3–5). The gated
integration test now also covers partial and full-remaining
refunds of a capture, retry/conflict/over-refund/
reverse-of-reversal refusal, refund-position reads, refund outbox
counts, and journal import of a reversal with re-import as a
duplicate; it must run against a disposable database
(`PAYLEDGER_TEST_DATABASE_URL`, see `docs/postgres.md`) before real
money trusts these refunds. Day 18's Compose stack makes that one
command.

## Trade-offs

- **No partial refund of a split.** Deliberate (see above). The
  escape hatch — post the partial as its own transaction — loses
  the link to the original, which is exactly the information a
  proportional-refund feature would need to model properly
  (per-recipient refundable amounts, rounding policy). That is a
  product feature, not a rounding hack.
- **No un-refund.** A mistaken refund is corrected by a new
  payment, which reads honestly in statements ("refund, then a
  new charge") instead of pretending the refund never happened.
- **Refunds can overdraw the payee.** When the merchant has
  already spent the money and holds nothing back, the refund still
  posts and the account goes negative. Refusing would leave the
  customer unrefunded because of the merchant's balance — a policy
  decision for limits and fraud checks (Day 11), not for the
  ledger core.
- **Reason is free text, capped at 500 characters.** Structured
  reason codes would reconcile better across systems; free text is
  what a human reads in a dispute. A code can be added alongside
  later without breaking the link model.
