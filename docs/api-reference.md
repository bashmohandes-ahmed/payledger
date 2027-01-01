# PayLedger API reference

Generated from [`api/openapi.yaml`](../api/openapi.yaml) by `go run ./cmd/payledger-apidocs` — do not edit by hand. The spec is the contract; contract tests drive every operation below against the real handlers.

Amounts are integer minor units, never floats. Mutating payment calls are idempotent per `idempotency_key`. Errors are `{"error":{"code":…,"message":…,"request_id":…}}`; branch on `code`. All routes except `GET /healthz` require an API key (`Authorization: Bearer <key>` or `X-API-Key`).

| Method | Path | Operation | Summary | Responses |
|---|---|---|---|---|
| GET | `/healthz` | `getHealth` | Liveness probe | 200 |
| GET | `/openapi.yaml` | `getOpenAPISpec` | This OpenAPI specification | 200, 401 |
| GET | `/docs` | `getDocs` | Human-readable API reference | 200, 401 |
| POST | `/v1/accounts` | `openAccount` | Open an account | 201, 400, 401, 409, 422, 429 |
| GET | `/v1/accounts/{id}/balance` | `getBalance` | Read posted, held and available balance | 200, 401, 404, 429 |
| POST | `/v1/transactions` | `postTransaction` | Post a balanced transaction | 201, 400, 401, 404, 422, 429 |
| GET | `/v1/transactions/{id}` | `getTransaction` | Read a transaction and its refund position | 200, 401, 404, 429 |
| POST | `/v1/transactions/{id}/reversals` | `createReversal` | Refund all or part of a transaction | 201, 400, 401, 404, 409, 422, 429 |
| GET | `/v1/reversals/{id}` | `getReversal` | Read one reversal and the refund position | 200, 401, 404, 429 |
| POST | `/v1/holds` | `reserveHold` | Reserve funds (phase one) | 201, 400, 401, 404, 422, 429 |
| GET | `/v1/holds/{id}` | `getHold` | Read one hold | 200, 401, 404, 429 |
| POST | `/v1/holds/{id}/capture` | `captureHold` | Capture all or part of a hold (phase two) | 201, 400, 401, 404, 409, 422, 429 |
| POST | `/v1/holds/{id}/release` | `releaseHold` | Release a hold without moving money | 200, 401, 404, 409, 429 |

Fees, FX conversion and limits/fraud checks are Go APIs today (Days 9–11) with no HTTP endpoints yet; they are absent from this reference rather than documented as shipped. See [docs/fees.md](fees.md), [docs/fx.md](fx.md) and [docs/limits.md](limits.md).
