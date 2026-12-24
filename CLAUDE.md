# billing

Stripe Billing, Adyen payments, and provider-neutral entitlement, for Go. README.md and CONTRIBUTING.md say how to build and test.

## Shared resources

- `go test ./...` uses `httptest` and never reaches Stripe, Adyen or a database: safe beside other
  sessions.
- The contract tests need stripe-mock on 127.0.0.1:12111. It keeps no state, so one
  container serves every session: if `billing-stripe-mock` is already running, use it rather
  than starting another on the same port.
