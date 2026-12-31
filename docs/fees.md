# Fees

Fees (Day 9) are configurable rules applied as **explicit entries,
never hidden adjustments**. A fee is its own line in the journal,
credited to a fee account anyone can audit — not a quiet reduction
of what the payee receives. Design rationale:
[ADR 0008](adr/0008-fees.md).

## The model: payer on top

`Ledger.PostWithFee` posts one balanced transaction:

| Account      | Entry              |
|--------------|--------------------|
| payer        | `-(principal+fee)` |
| payee        | `+principal`       |
| fee account  | `+fee`             |

The payee receives the full principal; the fee is charged to the
payer on top of it. The alternative (splitting the fee out of the
amount, payee receives `principal-fee`) is not a flag here — a
caller who wants that shape posts it directly with `Post`, where
every entry is still explicit.

A **zero fee** (zero rule, or a percentage that rounds to nothing
with no fixed part or minimum) posts exactly the two principal
entries. There is no zero-amount fee line — the ledger rejects
zero entries everywhere else, and a statement does not need one —
but the returned `FeeCharge` records `Fee == 0`, so "no fee was
charged" is a stated fact.

Payer, payee and fee account must be **three distinct accounts**,
and the fee account must exist and be in the rule's currency —
checked even when the fee computes to zero, so a misconfigured
rule fails on the first transaction rather than the first
non-zero one. A fee account equal to the payer would net the fee
away inside one balance: precisely the hidden adjustment this
design forbids.

## Fee rules

```go
rule := ledger.FeeRule{
    Currency:    "EUR",
    BasisPoints: 250, // 2.5% of principal
    FixedMinor:  30,  // plus 0.30 EUR flat
    MinMinor:    50,  // never less than 0.50 EUR (0 = no minimum)
    MaxMinor:    500, // never more than 5.00 EUR (0 = no maximum)
    Rounding:    ledger.RoundingHalfUp,
}
charge, duplicate, err := l.PostWithFee(ledger.PostWithFeeRequest{
    IdempotencyKey: "pay-123",
    PayerID:        "alice",
    PayeeID:        "bob",
    FeeAccountID:   "platform-fees",
    Principal:      10000, // 100.00 EUR to bob, fee 2.80 on top
    Rule:           rule,
})
```

The fee is `round(principal × basis_points / 10000) + fixed`,
then clamped to `[MinMinor, MaxMinor]` where set. Rules are
validated before anything moves:

- basis points `0..10000` (a rule over 100% is a configuration
  error, refused loudly);
- fixed, minimum and maximum non-negative, minimum not above
  maximum;
- a supported ISO 4217 currency (the rule is currency-scoped;
  all three accounts must match it);
- a known rounding mode.

**Rounding** applies only to the percentage part and is explicit,
because `principal × bps / 10000` rarely lands on a whole minor
unit: `half_up` (the default; exactly-half rounds up), `floor`
(truncate), or `ceil` (any fraction rounds up, so a non-zero
percentage always collects at least one minor unit before
clamps). The charge records the resolved mode. All arithmetic is
integer (`math/big` for the product, so a principal near
`math.MaxInt64` cannot overflow before the division); floats
never touch money. An unclamped fee that does not fit `int64`, or
a `principal+fee` that does not, is `ErrFeeOverflow` — refused,
never wrapped. A maximum clamp applies before the range check,
so a huge fixed fee under a cap simply charges the cap.

`ledger.CalculateFee(principal, rule)` is the pure calculation,
exported so a caller can quote a fee before posting it; the quote
and the charge run the same code.

## Idempotency, holds, reversals

- The client key identifies one charge. A retry with the same key
  and parameters returns the original `FeeCharge` with
  `duplicate=true` and moves no money — the fee is never charged
  twice. The same key with different parameters (including a
  different rule) is `ErrFeeKeyReused`. The transaction's own key
  is namespaced `fee:<client key>`.
- The payer's total debit respects **held funds** exactly like a
  direct posting: it cannot spend what an active hold reserved.
  With nothing held, the payer may go negative — the ledger
  records obligations; spending limits are Day 11.
- A fee transaction is a three-account original, so Day 6 reversal
  rules apply unchanged: **full reversal only**, mirroring every
  entry (payer, payee and fee account all made whole, fee
  included); a partial reversal is refused rather than rounded
  into existence.

## Durability

In journal mode, one `transaction_with_fee` record carries the
charge, the full rule snapshot and the balanced entries, appended
and fsynced before any balance moves. Recovery recomputes the fee
from the recorded rule and principal and refuses a record whose
fee or entries do not match — including the forbidden shape where
the fee was taken out of the principal with no fee entry — so the
journal cannot quietly rewrite what was charged.

## Honest limits

What Day 9 is: the fee engine in `internal/ledger`
(`PostWithFee`, `CalculateFee`, `GetFeeCharge`), durable in
journal/in-memory mode, with the semantics above under test.

What it is **not**, yet:

- **No HTTP endpoint.** Fees are a Go API today; there is no
  `POST /v1/...` route, so the running server cannot charge a fee.
  (Day 12's OpenAPI work is the natural place to add it with a
  contract, rather than inventing a route shape now.)
- **No Postgres implementation.** `internal/pgstore` has no fee
  table or migration, so Postgres mode cannot charge fees, and
  the journal importer refuses a journal containing
  `transaction_with_fee` records (unknown record type) rather than
  silently dropping the fee charges in it. No migration was added for schema nothing writes —
  dead schema would only drift. The pgstore wiring needs the same
  treatment holds and reversals got (table, row locks, outbox
  event), and, as with Days 3–8, no live Postgres was available in
  this environment to verify against, so none is claimed.
- **No stored fee schedules.** A rule is supplied per charge and
  snapshotted onto it; there is no named/versioned schedule
  registry to edit centrally. The snapshot is deliberate — a later
  schedule change must never rewrite what a past charge was — but
  schedule management itself belongs with multi-tenancy (Day 25).
- **One fee per payment.** Tiered pricing (different rates over
  thresholds), per-account overrides, tax/VAT splits and fee
  refunds as a separate concept are not modelled; a fee is
  refunded by reversing the whole transaction, or not at all.
