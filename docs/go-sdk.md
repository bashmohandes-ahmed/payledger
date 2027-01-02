# Go client SDK (Day 13)

`sdk/payledger` is a typed Go client for every operation in
`api/openapi.yaml`: health, accounts, transactions (plus a
`Transfer` helper for the common two-account payment), balances,
holds (reserve/capture/release/get), reversals and transaction
reads. Runnable example: `examples/go-client`.

```go
client := payledger.New("https://ledger.example.com",
    payledger.WithAPIKey(os.Getenv("PAYLEDGER_API_KEY")))
tx, err := client.Transfer(ctx, "order-42-payment", "EUR",
    "alice", "bob", 1250) // minor units, never floats
```

## Retry safety is the design centre

A request is retried only when replaying it cannot apply an
effect twice:

- GETs always; mutations only with an idempotency key (the
  server applies a key at most once and answers
  `duplicate=true` on replay); hold release, which the server
  defines as idempotent.
- `OpenAccount` is never retried — a replay after a lost
  response would return `account_exists` and hide whether the
  first call succeeded.
- Retries trigger on network errors, 429 and 502/503/504 only.
  Domain 4xx errors return immediately. Backoff is exponential
  with jitter; `Retry-After` wins over the computed delay
  (capped by `RetryPolicy.MaxDelay`). Default: 3 attempts,
  200ms base, 5s cap; `WithRetryPolicy` overrides, and
  `MaxAttempts: 1` disables retries.
- An empty idempotency key is generated once per call and
  reused across that call's retries. For operations the caller
  itself may retry later, pass a stable key of your own —
  that reuse is what makes the retry safe.

## Errors

Server errors surface as `*payledger.APIError` with the stable
`Code`, HTTP `Status`, `Message` and `RequestID`. Branch on the
code (`payledger.IsCode(err, "unknown_account")`), never on
message text. Context cancellation stops both the request and
any pending retry sleep.

## Honest limits

The SDK is hand-written against the Day 12 spec (no codegen
yet), covers only operations that exist over HTTP (fees/FX/
limits have no endpoints), and sets no timeout of its own —
bound calls with context.
