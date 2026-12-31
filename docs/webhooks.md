# Webhooks: signing, delivery, retry, delivery log

Roadmap Day 8 is webhooks with signed payloads, retry with backoff,
and a delivery log. All three have landed in `internal/webhook`:
signing (`sign.go`, the contract receivers code against), endpoint
registration (`endpoint.go`), the delivery engine (`dispatcher.go`),
and the delivery log (`delivery.go`, `store.go`). See ADR 0007 for
the decisions and the honest limits at the end of this document.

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

## Endpoints

An endpoint is a receiver URL, a signing secret, an event-type
filter, and an enabled flag:

- **URL must be HTTPS.** Plain HTTP is refused, except loopback
  (`localhost`, `127.0.0.1`, `[::1]`) for local development
  receivers that cannot present a trusted certificate. URLs with
  embedded credentials or fragments are refused.
- **Filter:** empty means every event type; a non-empty filter
  matches exactly the listed types. Unknown type names are rejected
  at registration, so a typo fails loudly instead of silently
  receiving nothing.
- **Secret:** resolved bytes in memory only. `SecretRef` names
  where the secret lives in the deployment's secret manager; the
  Postgres schema stores only the reference, never the secret. Use
  a long random secret (e.g. `whsec_` + 32 random bytes).
- **Disabled** endpoints receive nothing and keep their history.
  Disabling pauses; it does not delete.

## Delivery

`Dispatcher.Enqueue(event)` fans an outbox event out to every
enabled endpoint subscribed to its type — one delivery record per
(endpoint, event) pair, due immediately. It is safely repeatable:
re-enqueueing the same event returns the existing records instead
of double-delivering. `Dispatcher.ProcessDue()` claims due
deliveries and attempts each once; a worker should call it on a
ticker so retries happen even when no new events arrive.
`Dispatch(event)` is enqueue + process-due for callers that want
immediate delivery.

Each attempt POSTs the outbox envelope (`outbox.MarshalEnvelope`)
as JSON, signed at send time (a signature minted at enqueue would
be outside the replay window by retry time), with headers:

```
PayLedger-Signature: t=<unix>,v1=<hex HMAC-SHA256>
PayLedger-Event-Id: evt_...
PayLedger-Event-Type: transaction_posted
PayLedger-Delivery-Id: whd_...
```

The envelope's `attempt` field is 1-based and increments per
redelivery. Delivery is **at-least-once**: receivers must dedupe on
the event ID. Redirects are not followed — a 3xx is a permanent
failure, because following it would POST a signed payload to a host
nobody registered.

## Retry policy

| Receiver behaviour        | Outcome                                             |
|---------------------------|-----------------------------------------------------|
| 2xx                       | delivered                                           |
| 429                       | retry; `Retry-After` honoured as a floor, capped at 1h |
| 5xx                       | retry with exponential backoff + jitter             |
| network error / timeout   | retry with backoff                                  |
| other 4xx, 3xx            | dead immediately — the receiver understood and refused, or is misconfigured; resending identical bytes cannot change the answer |

Backoff is the outbox schedule (`outbox.DefaultBackoff`: 1s, 2s,
4s, … capped at 5 minutes, ±20% jitter) and the default budget is
8 attempts total, after which the delivery goes **dead** and needs
a human. One attempt is bounded by a 10s timeout. If an endpoint
is disabled after enqueue, its deliveries defer without consuming
attempts and resume automatically when it is re-enabled.

## Delivery log

Every (endpoint, event) pair has one record: status
(`pending` → `failed` → `delivered`/`dead`), completed attempts,
next attempt time, last HTTP status code, last error, and
timestamps. Query it by endpoint ("what did we send them?"), by
event ("everywhere this event went"), or by status, via
`Store.ListDeliveries`. The log never contains the signing secret,
the response body, or the endpoint URL — transport errors are
stripped of the URL before recording, because URLs can carry
tokens.

## Honest limits

- **In-memory store.** Registrations and the delivery log live in
  the dispatching process (`webhook.MemoryStore`) and do not
  survive a restart. Migration `0006_webhooks` defines the
  Postgres tables (`webhook_endpoints`, `webhook_deliveries`) with
  the same model, constraints and indexes, but the pgstore wiring
  that reads/writes them is **not built yet** — Postgres-backed
  delivery does not work today, and no live-Postgres result is
  claimed. Until that wiring lands, webhooks are a development and
  integration-testing facility, not the delivery record for real
  money.
- **No HTTP API for endpoints yet.** Registration is a Go call;
  exposing it over the API (with per-tenant ownership) belongs
  with multi-tenancy (Day 25) and the admin dashboard (Day 26).
- **Sequential attempts.** `ProcessDue` attempts a batch one
  delivery at a time (bounded by the per-attempt timeout). The
  store's claim contract already allows several dispatchers to run
  concurrently; parallelism inside one dispatcher is a later
  scaling knob.
- **No automatic endpoint disabling** after repeated failures, and
  no dead-delivery requeue API yet; both are operator tooling that
  belongs with the durable store.
