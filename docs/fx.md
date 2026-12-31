# FX conversion (Day 10)

Converting between currencies without breaking the ledger's core
invariant — every transaction single-currency, entries summing to
zero — and without hiding the rate, the rounding, or the platform's
position.

## Quotes (`internal/fx`)

A `Quote` is a priced offer: id, from/to currencies, an exact
rational `Rate`, a `Source` naming where the rate came from, and a
validity window `[IssuedAt, ExpiresAt)`.

- **Rates are exact rationals, never floats.** `ParseRate("1.085")`
  is 217/200. Parsing is strict (no exponent notation, signs, or
  separators; ≤12 fractional digits), same philosophy as
  `money.ParseMinor`. `Rate.Inverse()` is the exact reciprocal.
- **Quotes expire, and conversion refuses stale ones.** Expiry is
  exclusive; converting before issuance is also refused. Validity
  windows longer than `MaxQuoteValidity` (1 hour) cannot be issued
  at all — a longer window is a bug or a stale-rate lock-in.
- **Same-currency pairs are refused.** That is a plain transfer;
  letting it wear an FX costume would pollute the FX audit trail.
- **Rounding is explicit**: `half_up` (default), `floor`, `ceil`,
  applied once to the exact rational result and recorded on the
  conversion.
- **Nothing vanishes or wraps.** A result rounding to zero minor
  units is refused (`ErrConversionTooSmall`); overflow past int64
  minor units is refused (`ErrConversionOverflow`).
- **Exponents are arithmetic, not formatting.** Converting minor
  units accounts for `10^(expTo − expFrom)` using the ISO 4217
  exponents in `internal/money`: 100.00 EUR → JPY at 160.5 is
  16050 JPY minor units, and 10.000 KWD → USD at 3.25 is 3250.

`fx.ConvertMinor` is the pure arithmetic without the quote clock;
journal recovery uses it to recompute recorded conversions.

## Conversion in the ledger (`internal/ledger/fx.go`)

`Ledger.ConvertFX` posts two balanced single-currency legs through
FX clearing accounts. For A EUR minor → B USD minor:

```
EUR leg:  payer            −A     USD leg:  fx clearing USD  −B
          fx clearing EUR  +A               payee            +B
```

The clearing pair is where the platform's FX position accumulates
as visible, reconcilable balances. A single mixed-currency
transaction (payer −A EUR, payee +B USD) cannot sum to zero in any
currency and is refused by construction.

- The four accounts (payer, payee, both clearing) must be distinct
  and currency-matched to the quote. Clearing = payer would net
  the debit away; clearing = payee would blur platform position
  into merchant receipts.
- The held-funds guard applies to the payer's debit, as in `Post`.
- **Idempotency** mirrors fees: same key + same parameters returns
  the original conversion (`duplicate=true`), even after the quote
  expires — the retry asks about a conversion that already
  happened. Same key + different parameters is `ErrFXKeyReused`.
  Leg transaction keys are namespaced `fx:<key>:from` / `:to`.
- **Durability**: one `transaction_with_fx` journal record carries
  the quote snapshot (rate as exact numerator/denominator), both
  amounts and both legs, fsynced before balances move. Recovery
  recomputes the converted amount from the snapshot and rejects a
  record whose amount or legs do not match. Quote expiry is a
  live-path check; recovery re-checks quote shape/window but does
  not re-litigate expiry against today's clock.

## Honest limits

- **Journal/in-memory mode only.** No HTTP endpoint (belongs with
  Day 12's OpenAPI contract) and no Postgres implementation — no FX
  table or migration was added for schema nothing writes, and the
  journal importer refuses journals containing FX records rather
  than dropping them. No live Postgres was available to verify
  against (same limit as Days 3–9).
- **No rate feed.** Quotes are supplied by the caller from whatever
  provider they trust; fetching/caching/failover is not built and
  not claimed.
- **No spread/markup model.** The quote rate is the applied rate,
  exactly. A platform margin would be an explicit fee (Day 9) or
  an explicit rate adjustment on the quote, never a silent shave
  inside conversion.
- **No conversion reversal helper.** Reversing an FX conversion at
  the original rate vs a new rate is a policy decision; the legs
  are ordinary transactions, and a dedicated reversal belongs with
  that decision, not guessed here.
