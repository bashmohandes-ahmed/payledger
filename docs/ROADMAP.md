# Roadmap

Thirty days, one shipped increment per day, from ledger core to a payment
platform a fintech team would recognise. Order matters: durability before
features, correctness before scale.

- [x] Day 1 — Double-entry core: balanced entries, integer minor units,
      idempotency keys, currency-scoped accounts, HTTP API, race-clean tests.
- [x] Day 2 — Durable persistence: append-only journal with CRC + fsync,
      write-ahead logging, crash recovery with torn-tail handling, money
      parse/format helpers with ISO 4217 exponents.
- [x] Day 3 — Postgres store: schema, migrations, transactional posting
      (accounts/transactions/entries), journal import tool.
      (Driver-agnostic over database/sql; live-Postgres integration
      test gated on PAYLEDGER_TEST_DATABASE_URL — see ADR 0002.)
- [x] Day 4 — Transactional outbox: events written in the same transaction
      as the posting, relay process publishing them.
      (Postgres mode only; at-least-once with leases/backoff/dead-letter;
      live-Postgres test gated as Day 3 — see ADR 0003.)
- [x] Day 5 — Holds/authorisations: two-phase payments (reserve → capture
      or release), available vs. posted balance.
      (Partial capture releases the remainder; lazy expiry + sweep;
      both stores, hold outbox events in Postgres mode — see ADR 0004.)
- [x] Day 6 — Refunds and reversals as first-class reversing entries linked
      to the original transaction.
      (Cumulative partial refunds capped at what the original moved;
      multi-account originals reverse in full only; both stores,
      transaction_reversed outbox event in Postgres mode — see ADR 0005.)
- [x] Day 7 — API hardening: API keys, request IDs, structured errors,
      rate limiting.
      (Fail-closed startup without keys unless dev mode is opted
      into; digests only, constant-time compare; per-key token
      bucket, in-memory per process — see ADR 0006.)
- [x] Day 8 — Webhooks: signed payloads (HMAC), retry with backoff,
      delivery log.
      (Signing landed 2026-12-28; delivery engine, retry
      classification and delivery log 2026-12-29 on an in-memory
      store — migration 0006 defines the Postgres tables, pgstore
      wiring not yet built, so no durable/Postgres delivery is
      claimed — see ADR 0007.)
- [x] Day 9 — Fees: fee accounts and configurable fee rules applied as
      explicit entries, never hidden adjustments.
      (Payer-on-top model in journal/in-memory mode: bps + fixed
      rules with min/max clamps and explicit rounding, journaled
      with the rule snapshot — no HTTP endpoint or Postgres wiring
      yet, so neither is claimed — see ADR 0008.)
- [x] Day 10 — FX conversion: rate quotes with expiry, conversion as a
      balanced multi-currency transaction through FX clearing accounts.
      (Exact rational rates, explicit rounding, two balanced
      single-currency legs, journaled quote snapshot with
      recovery recomputation; journal/in-memory mode — no HTTP
      endpoint, Postgres wiring or rate feed yet, so none is
      claimed — see ADR 0009.)
- [x] Day 11 — Limits and fraud checks: per-account velocity limits,
      configurable rules, hold-for-review state.
      (Allow/hold/deny with stable reasons, sliding-window count and
      amount velocity, review queue with TTL and reservation
      release on reject/expiry, idempotent evaluation; in-memory —
      no HTTP endpoint or durable state yet, so neither is claimed
      — see ADR 0010.)
- [x] Day 12 — OpenAPI spec + generated reference docs; contract tests
      against the spec.
      (OpenAPI 3.1 for the 13 existing operations, embedded and
      served at GET /openapi.yaml with a generated GET /docs
      reference, docs/api-reference.md generated and byte-checked;
      contract tests drive every declared operation against the
      real handlers. Fees/FX/limits absent until they get HTTP
      endpoints — see ADR 0011.)
- [x] Day 13 — Go client SDK with idempotent-retry helpers.
      (Typed client for all 13 operations in `sdk/payledger`;
      retries only where replay cannot double-apply — GETs,
      idempotency-keyed mutations with the same key across
      attempts, idempotent hold release; OpenAccount never
      retried. 429/502/503/504 + network errors, Retry-After
      honoured, domain 4xx immediate — see ADR 0012.)
- [ ] Day 14 — TypeScript client SDK.
- [ ] Day 15 — Python client SDK.
- [ ] Day 16 — CLI tool: accounts, posting, balance, journal inspection
      and verification.
- [ ] Day 17 — Observability: Prometheus metrics, structured logging,
      OpenTelemetry tracing.
- [ ] Day 18 — Docker image + Compose stack (API, Postgres, relay).
- [ ] Day 19 — Kubernetes manifests: deployment, probes, config, secrets
      handling, horizontal scaling notes.
- [ ] Day 20 — Load tests: sustained posting throughput and latency with
      published, reproducible numbers.
- [ ] Day 21 — Chaos tests: kill -9 mid-posting, disk-full and slow-disk
      behaviour, recovery verification.
- [ ] Day 22 — Reconciliation: balance snapshots, journal-vs-balances
      audit job, drift detection.
- [ ] Day 23 — Statements and exports: per-account statements (JSON/CSV),
      date-range queries with pagination.
- [ ] Day 24 — Scheduled/recurring payments.
- [ ] Day 25 — Multi-tenancy: tenant-scoped accounts, keys and limits.
- [ ] Day 26 — Admin dashboard: accounts, transactions, holds, webhook
      deliveries.
- [ ] Day 27 — Backup and restore: point-in-time recovery runbook, tested
      restore drill.
- [ ] Day 28 — Security review: threat model, dependency audit, fuzzing
      the money parser and journal decoder.
- [ ] Day 29 — Performance pass: profiling, batching where safe, benchmark
      suite in CI.
- [ ] Day 30 — v1.0 release: changelog, architecture overview, demo,
      SLOs and runbooks.
