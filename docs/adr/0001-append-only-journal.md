# ADR 0001: Append-only journal before Postgres

Date: 2026-12-22
Status: accepted

## Context

Day 1's ledger is in-memory: restart the process and every balance is gone.
A ledger that forgets is worse than no ledger — clients were told money
moved. Persistence is therefore Day 2's job, ahead of any new feature.

The long-term store is Postgres (Day 3): transactional posting, indexes,
operational tooling. The question was whether to go straight there or build
a file journal first.

## Decision

Build an append-only journal file first (`internal/store`), structured as a
write-ahead log:

- One newline-delimited JSON envelope per record:
  `{"v":1,"crc":…,"data":{…}}`, CRC-32 over the exact `data` bytes.
- Record types: `account_opened`, `transaction_posted` (idempotency key,
  currency, entries, transaction ID, timestamp).
- The ledger appends the record and fsyncs **before** mutating in-memory
  state and before acknowledging the request (write-ahead). A failed append
  leaves state untouched, so the client can retry with the same idempotency
  key.
- On startup the journal is replayed to rebuild accounts, balances, the
  idempotency map and the ID sequence, re-checking every ledger invariant
  as records apply.
- Replay stops at the first incomplete or CRC-mismatching record and
  reports a truncated tail; recovery truncates that tail before new
  appends are accepted. Appending to a non-empty journal that has not been
  replayed is refused outright.

## Why not Postgres immediately

- **The journal is the ledger's natural shape.** A double-entry journal is
  already an append-only log; balances are a fold over it. Writing the WAL
  first forces the recovery semantics (what exactly is acknowledged, what a
  crash mid-write means, how idempotency survives restart) to be designed
  and tested explicitly, instead of inheriting whatever a database happens
  to guarantee and hoping it matches.
- **It becomes the import path.** Day 3's Postgres store will import this
  journal, and the journal remains a portable audit export afterwards.
- **Zero-dependency durability now.** The binary stays a single static Go
  program that is safe to run anywhere today, while Postgres integration
  (schema, migrations, outbox) gets its own day rather than being rushed.

## Trade-offs

- **fsync per record caps write throughput.** Every acknowledged posting
  waits for the disk. That is the correct default for money — acknowledged
  must mean durable — and batching/group-commit can be added later with
  measurements, not guesses. (No throughput numbers are claimed until the
  Day 20 load tests measure them.)
- **Replay is O(journal length) at startup.** Fine at this scale;
  snapshots/checkpoints are the known answer when it stops being fine, and
  Postgres largely moots it.
- **JSON lines are not compact.** In exchange, an operator can inspect the
  journal with `grep` during an incident. The envelope is versioned (`v`)
  so a binary format can replace it without ambiguity.
- **Single writer.** One process owns the journal file. Multi-instance
  deployment waits for Postgres; running two processes on one journal file
  is explicitly not supported.

## Torn-tail handling

A crash can interrupt a write, leaving a partial final line or a record
whose bytes do not match its CRC. That record was never fsync-acknowledged,
so discarding it cannot lose confirmed money movement — the client's retry,
carrying the same idempotency key, will either find the original
transaction (if the record did land) or post it fresh (if it did not).
Replay therefore stops at the first bad record rather than skipping it:
bytes after a break in the chain cannot be trusted to be complete, and
silently applying them could rebuild balances that never existed.
