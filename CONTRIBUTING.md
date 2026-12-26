# Contributing to PayLedger

PayLedger is a double-entry payment ledger engine in Go. Contributions that keep the ledger correct, auditable, and boring to operate are welcome.

## Before you start

- Open an issue describing the change and why it is needed, especially for anything touching posting, holds, balances, or migrations.
- Keep pull requests small and scoped to one logical change.

## Development

```bash
go vet ./...
go test ./... -race
```

The Postgres integration tests are gated on `PAYLEDGER_TEST_DATABASE_URL`; set it to a disposable database to run them. Never point it at a database holding real money data.

## Rules for ledger changes

- Money movement must stay transactional and idempotent: a retried request must never post twice.
- Schema changes go in a new numbered migration with a checksum; never edit a migration that has already shipped.
- New behaviour needs tests, including a concurrency/race test where balances or holds are involved.
- Architectural decisions get a short ADR under `docs/` explaining the trade-off.

## Reporting bugs and security issues

Open a GitHub issue with a minimal reproduction. For anything that could move or lose money, do not post exploit details publicly first; contact the maintainer through the profile linked in the README.
