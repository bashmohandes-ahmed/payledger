# API hardening (Day 7)

Authentication, request IDs, structured errors and rate limiting
wrap every route (`internal/apimiddleware`). Design reasoning is
in [ADR 0006](adr/0006-api-hardening.md); this page is the
operator/client contract.

## Configuration

| Variable | Meaning |
|---|---|
| `PAYLEDGER_API_KEYS` | Comma-separated `label:key` pairs, e.g. `checkout:9f2c…,billing:41ab…`. A bare key gets an automatic `key-N` label. Keys: 16–512 chars, no commas. Required unless dev mode is opted into. |
| `PAYLEDGER_ALLOW_UNAUTHENTICATED` | `1`/`true`/`yes`/`on` runs with **no auth at all**. Local development only. Ignored when keys are configured (keys always win). |
| `PAYLEDGER_RATE_LIMIT_RPS` | Sustained requests/second per key (default `100`; `0` disables rate limiting). |
| `PAYLEDGER_RATE_LIMIT_BURST` | Token-bucket size per key (default: `ceil(RPS)`). |

**Fail-safe startup:** with no keys configured and no explicit
`PAYLEDGER_ALLOW_UNAUTHENTICATED=1`, the server refuses to start
and says how to fix it. A forgotten env var in a deploy must never
silently serve money movement to anyone who can reach the port.

```bash
# production-shaped
export PAYLEDGER_API_KEYS="checkout:$(openssl rand -hex 32)"
go run ./cmd/payledger

# local development, no auth (never expose this port)
PAYLEDGER_ALLOW_UNAUTHENTICATED=1 go run ./cmd/payledger
```

Generate keys with `openssl rand -hex 32` (or any CSPRNG). The
server stores only SHA-256 digests of keys, compares in constant
time, and never logs key material — startup logs name labels
only. **Rotation:** add `checkout-2027:<new key>` alongside the
old label, move clients over, then remove the old entry and
restart. Each label has its own rate-limit bucket, so rotation
does not share or reset limits.

## Authenticating

Send the key as a bearer token or a dedicated header (both, if
present, must agree):

```bash
curl -H "Authorization: Bearer $API_KEY" localhost:8080/v1/accounts/bob/balance
curl -H "X-API-Key: $API_KEY"            localhost:8080/v1/accounts/bob/balance
```

Missing, wrong or ambiguous keys all get the same structured
`401 unauthorized` (distinguishing them would help an attacker).
Keys are bearer secrets: terminate TLS in front of the server
(reverse proxy / load balancer) — this process speaks plain HTTP
and a key sent over cleartext is a key given away.

`GET /healthz` is the one open endpoint: no key, no rate limit,
returns `{"status":"ok"}`. It is liveness only (the process is
up) and reveals nothing about the store or configuration.

## Request IDs

Every response carries `X-Request-ID`. A client-supplied ID is
honoured when it is 8–128 characters of `[A-Za-z0-9._-]` (UUIDs
fit); anything else is replaced with a generated `req_<hex>` ID
rather than reflected into logs. The same ID appears as
`request_id` in error bodies and in server logs for internal
errors, so a client reporting a failure can name the exact
request.

## Structured errors

Every non-2xx response has one shape:

```json
{"error": {"code": "unknown_account", "message": "unknown account", "request_id": "req_…"}}
```

`code` is the stable contract — branch on it, never on `message`
text. Messages never contain wrapped internal detail (account
IDs, balances, database text); unexpected failures collapse to
`500 internal_error` / `"internal error"`, with the real error
logged server-side against the request ID.

| Status | Codes |
|---|---|
| 400 | `invalid_json` (malformed JSON, trailing data, wrong types) |
| 401 | `unauthorized` |
| 404 | `not_found` (unknown route), `unknown_account`, `unknown_hold`, `unknown_transaction`, `unknown_reversal` |
| 405 | `method_not_allowed` (with `Allow`) |
| 409 | `account_exists`, `hold_not_active`, `capture_key_reused`, `reversal_key_reused`, `cannot_reverse_reversal`, `transaction_exists` |
| 413 | `request_too_large` (body over 1 MiB) |
| 422 | `validation_failed` (missing/invalid fields), `unbalanced_entries`, `currency_mismatch`, `empty_entries`, `zero_amount_entry`, `empty_account_id`, `invalid_currency`, `empty_idempotency_key`, `insufficient_available_balance`, `invalid_hold_amount`, `capture_exceeds_hold`, `hold_same_account`, `hold_expiry_in_past`, `invalid_reversal_amount`, `refund_exceeds_original`, `partial_reversal_unsupported`, `invalid_reversal_reason`, `amount_overflow` |
| 429 | `rate_limited` (with `Retry-After`) |
| 500 | `internal_error` |

This replaces the Day 1–6 flat `{"error": "<text>"}` shape — a
deliberate breaking change while the API is pre-1.0 and has no
external clients to strand.

## Rate limiting

A token bucket per API-key label (per client IP in
unauthenticated dev mode): `PAYLEDGER_RATE_LIMIT_BURST` tokens,
refilling at `PAYLEDGER_RATE_LIMIT_RPS`. Responses carry
`X-RateLimit-Limit` (bucket size), `X-RateLimit-Remaining` and
`X-RateLimit-Reset` (Unix time the bucket is full again) so
clients can self-pace. Over the limit: `429 rate_limited` with
`Retry-After` seconds — wait at least that long; retrying sooner
only spends goodwill, and idempotency keys make the retry safe.

Honest limits:

- **Per-process.** Buckets live in memory; behind N replicas the
  effective limit is N× the configured one. A shared limiter
  belongs with multi-tenancy (Day 25).
- **Unauthenticated floods** are refused at auth (cheap), but not
  rate-limited per source — that is the reverse proxy's job.
- `X-Forwarded-For` is **not** trusted for the IP fallback (it is
  client-controlled unless a known proxy overwrites it).
  Authenticated traffic is limited per key regardless of proxying.
- Keys have **no scopes** yet: any valid key can call every
  endpoint. Per-tenant keys, scopes and limits are Day 25.
- Request bodies are capped at 1 MiB and must be a single JSON
  object; server read/write/idle timeouts bound slow clients.
