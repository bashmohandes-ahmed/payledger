# ADR 0012 — Go client SDK: retries only where replay is safe

Date: 2027-01-02 · Status: accepted

## Context

Day 12 froze the HTTP contract in OpenAPI. Day 13 is the first
SDK (Go; TypeScript and Python follow on Days 14–15). The hard
part of a payments client is not JSON — it is what happens when
a response is lost after the server applied the payment.

## Decision

- Retry only replay-safe requests: GETs, idempotency-keyed
  mutations (same key across attempts), and server-idempotent
  hold release. `OpenAccount` is excluded because its replay
  error (`account_exists`) is indistinguishable from a real
  conflict.
- Retry on network errors, 429, 502/503/504 — not on domain
  4xx, and not on plain 500 (a bug report, not a transient).
- `Retry-After` overrides computed backoff, capped; backoff is
  exponential with jitter; context cancels sleeps too.
- Errors are typed (`APIError`) around the server's stable
  codes; amounts stay integer minor units end to end.

## Why

Idempotency keys already make server-side replay safe (Day 1);
the SDK's job is to never replay anything the server cannot
dedupe, and to make the safe path the default path. A client
that retries everything is how double charges happen.
