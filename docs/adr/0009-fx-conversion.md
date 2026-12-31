# ADR 0009: FX conversion through clearing accounts at exact rational rates

Date: 2026-12-31 · Status: accepted · Day 10

## Context

Day 1 made every transaction single-currency with entries summing
to zero, and rejected cross-currency entries with "FX is a separate,
explicit step". Day 10 is that step. The questions: what shape the
money movement takes, how rates are represented, and how staleness
and rounding are handled.

## Decision

1. **Two balanced legs through FX clearing accounts**, one per
   currency, posted atomically under one journal record. The
   clearing balances are the platform's visible FX position. A
   mixed-currency transaction cannot conserve in any currency and
   is not representable.
2. **Rates are exact rationals** parsed from decimal strings
   (big.Int numerator/denominator), journaled as the exact
   fraction. Floats never touch rates, for the same reason they
   never touch money: recomputation must be exact, forever.
3. **Quotes expire** (exclusive expiry, ≤1h validity, source
   attribution required) and conversion refuses stale or
   not-yet-valid quotes. Idempotent retries of an already-applied
   conversion still return the original after expiry.
4. **Rounding is a named mode** (`half_up`/`floor`/`ceil`) applied
   once to the exact result and recorded. Zero results and int64
   overflow are refused, never posted or wrapped.
5. **Four distinct accounts** (payer, payee, clearing-from,
   clearing-to), currency-matched to the quote — the Day 9
   anti-hidden-adjustment rule applied to FX.
6. **Recovery recomputes** the converted amount from the journaled
   rate snapshot and rejects mismatched amounts/legs, mirroring
   fee recovery (ADR 0008).

## Consequences

- The platform's FX position is two ordinary account balances per
  currency pair direction, reconcilable with existing tooling;
  statements (Day 23) will show conversion legs as normal entries.
- No spread is taken inside conversion. Margin, if wanted, is an
  explicit fee or an adjusted quote — visible either way.
- Journal/in-memory only, like fees: no HTTP endpoint, no Postgres
  FX tables, no rate feed. Those are stated limits in
  `docs/fx.md`, not implied features.
