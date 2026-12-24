# Contributing

Issues and pull requests are welcome. For anything larger than a fix, open an issue first so
the design can be agreed before the code is written. Report vulnerabilities privately: see
[SECURITY.md](SECURITY.md).

## Before you send a change

CI runs, and a change must pass:

```sh
gofmt -l .
go vet ./...
golangci-lint run
go mod tidy -diff
go test -race -shuffle=on ./...
```

and the contract tests, which send every request to
[stripe-mock](https://github.com/stripe/stripe-mock), Stripe's own mock built from its
OpenAPI spec, and fail on any parameter the spec does not allow:

```sh
docker run --rm -p 127.0.0.1:12111:12111 stripe/stripe-mock:v0.208.0
STRIPE_MOCK_URL=http://127.0.0.1:12111 go test -run 'TestEveryRequest|TestAnUnknownProration' ./stripe
```

- Add a test that fails without your change.
- For a Stripe request or response, link the page of Stripe's API reference that documents
  it, at the version in `APIVersion`, and send it in `TestEveryRequestIsOneStripeAccepts`.
- The package depends on the standard library alone. A dependency has to earn its place.
- Title the pull request as a [Conventional Commits](https://www.conventionalcommits.org/)
  header, such as `fix: …`, written for a user. Mark a breaking change with `!`, as in
  `feat!: …`, and start a paragraph of the description with `BREAKING CHANGE:` saying what
  users must change. CI fails a change to the exported API that is not marked. Until v1 a
  breaking change is allowed in a minor version.
- Pull requests are merged with a merge commit, and each merge to main that changes a Go
  file or go.mod is released by CI: `feat` is a minor version, a breaking change is a minor
  version until v1, and anything else is a patch. The `BREAKING CHANGE:` paragraph goes
  into the release notes as it stands, so write it to be read on its own. Push a tag by
  hand only for a prerelease, such as `v0.3.0-rc.1`.
