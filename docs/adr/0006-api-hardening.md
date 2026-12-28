# ADR 0006: API hardening — fail-closed keys, structured errors, per-key limits

Date: 2026-12-28
Status: accepted

## Context

Days 1–6 built a ledger that is careful with money and careless
about who is asking: any client that could reach the port could
open accounts and move funds, errors were flat
`{"error": "<text>"}` strings (with internal detail wrapped into
them, and unrecognised failures reported as 422 with the raw
error text), and nothing bounded request rate or body size. For a
system whose whole pitch is "production standards", the front
door has to match the vault.

## Decision

- **Fail closed.** `PAYLEDGER_API_KEYS` configures labelled keys
  (`checkout:<key>,billing:<key>`). With no keys and no explicit
  `PAYLEDGER_ALLOW_UNAUTHENTICATED=1`, startup is refused with
  instructions. The dangerous state — serving unauthenticated
  because an env var was forgotten — is the one that must be
  impossible to reach by accident; local development opts in by
  name, gets a loud startup warning, and keys always win over the
  opt-in if both are set. The alternative (default-open with a
  warning) optimises for the first five minutes of a demo against
  every deploy after it.
- **Keys are hashed, never retained.** Only SHA-256 digests are
  stored, compared in constant time against every entry (no
  early exit), and key material never appears in logs, errors,
  config summaries or response bodies — parse errors name the
  entry index and label, not the entry. A fast hash is correct
  here, unlike passwords: keys are enforced to be 16+ characters
  and meant to be CSPRNG output (`openssl rand -hex 32`), so
  there is no dictionary for a slow KDF to defend; what matters
  is that a memory/log leak does not hand out usable credentials.
  Labels exist so rotation is add-new, move clients, remove-old,
  and so logs and rate limits can name a key without naming the
  secret. Keys travel as `Authorization: Bearer` or `X-API-Key`;
  both present and disagreeing is refused as ambiguous. Missing,
  wrong and ambiguous all return the identical 401.
- **Health stays open, and says almost nothing.** `GET /healthz`
  needs no key and is never rate-limited (probes carry no client
  credentials, and throttling a probe kills healthy processes),
  returns only `{"status":"ok"}`, and is liveness, not readiness:
  it does not probe the store, because a health check that fails
  on a slow disk gets healthy processes restarted into the same
  slow disk.
- **Request IDs, honoured but sanitised.** A client
  `X-Request-ID` is kept when it matches a conservative shape
  (8–128 chars of `[A-Za-z0-9._-]`), else replaced with a
  generated `req_<128-bit hex>`. The ID is echoed on every
  response — including 401/429/404/405, because the middleware is
  outermost — and embedded in error bodies, so client reports and
  server logs join up. Reflecting arbitrary inbound IDs into logs
  would be a log-injection hole; generating always would break
  end-to-end tracing. This is the middle path.
- **Structured errors with stable codes.** Every non-2xx is
  `{"error": {"code", "message", "request_id"}}`. Each ledger
  sentinel maps to a published code (`unknown_account`,
  `insufficient_available_balance`, …) and the sentinel's own
  message — wrapped detail (which account, what balance) is
  stripped, so errors confirm nothing beyond the code. Malformed
  JSON is 400 `invalid_json`, missing fields 422
  `validation_failed`, unknown routes and wrong methods get the
  same shape (404 `not_found`, 405 with `Allow`) instead of
  net/http plain text, bodies over 1 MiB get 413, and anything
  unrecognised is a generic 500 `internal_error` with the real
  error logged against the request ID. This breaks the Day 1–6
  flat error shape deliberately, pre-1.0, before external
  clients exist to strand.
- **Per-key token bucket.** Burst + sustained RPS per key label
  (per client IP in dev mode), 429 with `Retry-After`, and
  `X-RateLimit-*` headers on allowed responses so clients
  self-pace. Auth runs before limiting so identity is the
  authenticated label, not a spoofable address;
  `X-Forwarded-For` is never trusted. Defaults (100 rps, burst
  100) are generous for a ledger API and exist to stop runaway
  clients, not to meter product tiers.

## Verification, honestly

Verified under `go vet` and `go test ./... -race`, plus a smoke
run of the real binary (startup refusal without keys; health
open; 401 structured; keyed 201 with honoured request ID; burst
exhaustion → 429 with `Retry-After`; key absent from server
log): key parsing (labelled/bare/colon keys, duplicate label/key,
short keys, no key material in errors), constant-time-path
authentication outcomes, bearer/header/ambiguous handling,
request-ID honour/replace/uniqueness, token-bucket burst/refill/
cap/per-identity isolation, exactly-burst-many successes under
200-way concurrency, config fail-safe/dev-opt-in/keys-win and
invalid values, the assembled chain, and end-to-end handler
behaviour including 500 non-leakage and 413.

Not verified: anything against a live Postgres (none available
in this environment, same limit as Days 3–6 — the middleware is
store-agnostic and the gated integration test is unchanged), and
behaviour behind a real TLS-terminating proxy.

## Trade-offs

- **In-memory, per-process limiting.** Behind N replicas the
  effective limit is N× configured. A shared store (Redis,
  Postgres) for counters is real infrastructure with its own
  failure modes; it belongs with multi-tenancy (Day 25), where
  limits become per-tenant product policy. Until then the limit
  is a safety valve, not a billing meter.
- **No scopes or tenancy.** Any valid key can call every
  endpoint. Labelled keys make the Day 25 migration (tenant →
  keys → scopes/limits) a config change rather than a redesign,
  but today a leaked checkout key is a leaked everything key.
- **Unauthenticated requests are not rate-limited.** Auth refusal
  is cheap (one hash + comparisons), but a volumetric flood is
  the reverse proxy's problem; pretending an in-process IP bucket
  solves it would be theatre. The IP fallback exists for dev
  mode, where there is no key identity.
- **Breaking error shape.** Clients written against Days 1–6
  must move from `error` string to `error.code`. Accepted
  pre-1.0; after v1.0 this would need a versioned route.
- **Plain HTTP.** TLS termination is delegated to the proxy/load
  balancer in front, as in most production deployments; the docs
  say so plainly because bearer keys over cleartext are given
  away. Native TLS can come with the deployment days (18–19) if
  the topology wants it.
