# Security

## Reporting a vulnerability

Please report a vulnerability privately, through
[GitHub's security advisories](https://github.com/shutthegoatup/billing/security/advisories/new),
not in a public issue. Say what you found, how to reproduce it and which version you used.

You should have an answer within a week. A fix is released as a new version, with an
advisory that credits you unless you ask otherwise.

## Supported versions

Until v1, only the latest release gets fixes.

## What billing trusts

- Stripe and Adyen, over TLS, with the key each is given.
- Not a webhook's sender: an event is read only once its signature matches one of the
  endpoint's secrets, and its timestamp is inside the tolerance. The host limits the body's
  size before it is read.
- Not an event's order, nor what it carries: Stripe delivers late and out of order, and
  `Event.Created` is in whole seconds, so the host stores what `Client.Refresh` fetches.
- Not an Adyen notification's sender: each notification is read only once its HMAC
  signature matches one of the endpoint's keys. Adyen signs no time, so one delivered
  before can be delivered again: the host counts each once and keeps the endpoint behind
  basic authentication.
