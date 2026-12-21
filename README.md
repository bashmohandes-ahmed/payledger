# PayLedger

**A double-entry payment ledger engine in Go** — the core system every fintech, bank and payment company runs on, built to production standards.

Money movement is unforgiving: balances must never drift, retries must never double-charge, and every cent must be traceable. PayLedger implements the ledger heart of a payment system:

- **Double-entry accounting** — every transaction balances to zero across accounts; unbalanced entries are rejected.
- **Integer minor units** — amounts are `int64` cents, never floats. No rounding drift, ever.
- **Idempotency keys** — a retried payment is acknowledged, never applied twice.
- **Append-only journal** — entries are immutable; corrections are reversing entries, preserving the full audit trail.
- **Multi-currency** — accounts are currency-scoped; cross-currency entries are rejected (FX is a separate, explicit step).
- **Concurrency-safe** — a single mutex-guarded journal with race-detector-clean tests.

## Why Go

Go is the language of payment and infrastructure teams at companies across Germany (fintech Berlin/Munich), Canada (Toronto/Waterloo) and the US: fast, statically typed, excellent concurrency, trivial deployment.

## Run

```bash
go test ./... -race        # full test suite with race detector
go run ./cmd/payledger     # HTTP API on :8080
```

```bash
# open accounts
curl -XPOST localhost:8080/v1/accounts -d '{"id":"alice","currency":"EUR"}'
curl -XPOST localhost:8080/v1/accounts -d '{"id":"bob","currency":"EUR"}'
# move 25.00 EUR alice -> bob (idempotent)
curl -XPOST localhost:8080/v1/transactions -d '{
  "idempotency_key":"pay-123","currency":"EUR",
  "entries":[{"account":"alice","amount":-2500},{"account":"bob","amount":2500}]}'
curl localhost:8080/v1/accounts/bob/balance
```

## Roadmap

- Day 1: ledger core, HTTP API, tests ✅
- Persistence (Postgres, transactional outbox)
- Holds/authorisations (two-phase payments), refunds as reversing entries
- Webhooks with signed payloads + retry/backoff
- FX conversion service, fees, limits & fraud checks
- Load tests with published numbers, OpenAPI spec, Docker/Kubernetes

## Author

Ahmed Farag — https://bashmohandes-ahmed.github.io/
