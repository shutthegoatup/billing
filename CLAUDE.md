# billing

A Stripe Billing client for Go. README.md and CONTRIBUTING.md say how to build and test.

## Shared resources

None. The tests use `httptest` and never reach Stripe or a database, so `go test ./...` is
safe beside other sessions.
