# Webhooks: signing

Roadmap Day 8 is webhooks with signed payloads, retry with backoff,
and a delivery log. This document covers the part that has landed —
the signing core in `internal/webhook` — because it is the contract
receivers code against. Delivery (retry scheduling, delivery log,
endpoint management) is not built yet and is not described here as
if it were.

## Signature scheme

Every delivery carries one header:

```
PayLedger-Signature: t=1767225600,v1=<hex HMAC-SHA256>
```

The signed bytes are `"<unix timestamp>.<raw payload>"`, HMAC-SHA256
under the endpoint's signing secret. The timestamp is **inside** the
signed bytes, so a captured delivery cannot be re-dated to escape the
replay window: changing `t` breaks the signature.

Receivers should:

1. Read the **raw** request body. Verify against the bytes as sent —
   re-encoding parsed JSON changes key order/spacing and will
   (correctly) fail verification.
2. Reject timestamps more than 5 minutes from receiver time, in
   either direction (`webhook.DefaultTolerance`).
3. Compare signatures in constant time (`hmac.Equal`, never `==`).

`webhook.Verify(secret, header, payload, now, tolerance)` does all
three and distinguishes the failure modes receivers log differently:
`ErrMalformedHeader`, `ErrStaleTimestamp`, `ErrSignatureMismatch`,
`ErrEmptySecret`.

## Secret rotation

A header may carry several `v1` signatures
(`t=...,v1=<old>,v1=<new>`); verification accepts if **any** matches.
During rotation the sender signs with both secrets, receivers switch
at their own pace, then the old secret is dropped. Unknown header
keys are ignored, so a future `v2` scheme will not break today's
receivers.

## Example receiver

```bash
PAYLEDGER_WEBHOOK_SECRET=whsec_... go run ./examples/webhook-receiver
```

`examples/webhook-receiver` is a minimal HTTP receiver that verifies
the signature before acknowledging, and returns `400` with the failure
class otherwise. It is an example, not a production endpoint: no
persistence, no idempotency store — a real receiver must also dedupe
on the event ID, because delivery is at-least-once.
