# ADR 0011: The OpenAPI spec is a tested contract, not prose

Date: 2027-01-01 · Status: accepted

## Context

Day 12 adds an OpenAPI spec and generated reference docs, ahead
of the Go/TypeScript/Python SDKs (Days 13–15) that will generate
from it. The usual failure mode is a spec written once, then
drifting from the server until SDK users discover the difference
in production. The other failure mode is documenting endpoints
that do not exist yet because the roadmap says they will.

## Decision

- The spec describes only the HTTP surface that exists today.
  Fees, FX and limits are Go APIs without endpoints, so they are
  absent — stated in the spec description, not silently omitted.
- The spec is embedded in the binary and served at
  `GET /openapi.yaml` behind the same API-key auth as every
  non-health route; `GET /docs` renders the reference from it.
- The canonical `api/openapi.yaml` and the embedded copy must
  stay byte-identical, enforced by test.
- Contract tests drive every declared operation against the
  real handlers: status must be declared, required fields must
  exist, every operation must be covered, and the structured
  error shape is pinned.
- Reference docs are generated (`cmd/payledger-apidocs`) and
  the committed output is compared byte-for-byte in tests.
- Parsing uses a small line parser over the spec's known shape
  instead of a YAML dependency; the module stays
  dependency-free and a reformat that breaks parsing fails
  loudly.

## Why

- An SDK generated from a drifting spec exports the drift to
  every client. Making drift a test failure is cheaper than
  making it a support ticket.
- Serving the embedded spec means the contract a client reads
  is the contract that build implements, not whatever file
  happened to be on disk.
- Documenting unshipped endpoints as shipped is how integrators
  build against vapour; absence plus an explicit note is the
  honest shape, same as previous days' limits.

## Consequences

- Changing HTTP behaviour now means changing handler, spec and
  contract tests together; that friction is the point.
- The line parser is a deliberate constraint on spec formatting
  (two-space paths, quoted status codes). If the spec outgrows
  it, replacing the parser is a contained change in
  `internal/openapi`.
- Auth on `/openapi.yaml` and `/docs` means public integrators
  read the repo copy; key holders can always fetch the exact
  build's contract.
