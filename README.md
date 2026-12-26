# billing

[![Go Reference](https://pkg.go.dev/badge/github.com/shutthegoatup/billing.svg)](https://pkg.go.dev/github.com/shutthegoatup/billing)
[![CI](https://github.com/shutthegoatup/billing/actions/workflows/ci.yml/badge.svg)](https://github.com/shutthegoatup/billing/actions/workflows/ci.yml)

Charging for a product, for Go, in three packages:

- `stripe`: a Stripe Billing client, for when Stripe runs the billing engine.
  - Customers, and subscriptions to one price in some quantity: create, change the quantity
    with the proration you choose, cancel now or at the period's end.
  - The customer portal, or only its card-update flow, and whether a customer has a card
    on file.
  - A subscription's invoices, a page at a time.
  - Pausing collection while a tenant's standing blocks billing, so nothing accrues.
  - Webhooks: signature checks, a five-minute window against replays, and rolled secrets,
    and subscription events read whichever side of Stripe's 2025-03-31.basil change the
    endpoint is on.
  - Every request is pinned to one Stripe API version (`stripe.APIVersion`).
- `adyen`, experimental: subscription payments through Adyen's Checkout API, for when the
  host runs the billing engine itself. A first payment that stores the card, renewals
  charged to it without the shopper, refunds, stored cards, and verified notifications.
  Nothing in it has been run against Adyen yet, only against its API specification.
- `entitlement`: what a tenant's billing blocks now, in Kill Bill's terms (writes, the
  entitlement, billing changes, billing itself), from stages after an unpaid due date; and
  the problem a request is refused with because of the plan, its standing or a limit, as
  [mayi](https://github.com/shutthegoatup/mayi) defines it. It knows no provider.

No dependencies beyond the standard library. What a subscription buys — plans, tiers,
limits, seats — and where it is stored stay in the product. The packages keep nothing.

Status: v0.x. The API may change between minor versions until v1.

## Install

```sh
go get github.com/shutthegoatup/billing/stripe  # or /adyen, /entitlement
```

Go 1.26 or later.

## Stripe

```go
c := &stripe.Client{APIKey: os.Getenv("STRIPE_SECRET_KEY")}

customer, err := c.CreateCustomer(ctx, stripe.CustomerParams{
	Name: org.Name, Email: owner.Email, IdempotencyKey: "org:" + org.ID,
})
sub, err := c.CreateSubscription(ctx, stripe.SubscriptionParams{
	CustomerID: customer, PriceID: seatPrice, Quantity: members,
	Metadata:       map[string]string{"org": org.ID},
	IdempotencyKey: "subscribe:" + attempt.ID, // the host's record of this attempt, not the org
})

// One queued job per subscription, run whenever a member joins or leaves. It counts the
// seats when it runs, and keys the change with the membership version it counted.
sub, err = c.SetQuantity(ctx, sub, stripe.QuantityParams{
	Quantity: org.Members, Proration: stripe.ProrateNextInvoice,
	IdempotencyKey: fmt.Sprintf("seats:%s:%d", sub.ID, org.MembershipVersion),
})
```

In the webhook handler:

```go
hook := stripe.Webhook{Secrets: []string{os.Getenv("STRIPE_WEBHOOK_SECRET")}}

e, err := hook.Parse(body, r.Header.Get("Stripe-Signature"))
if err != nil { /* 400 */ }
if e.IsSubscription() {
	sub, err := c.Refresh(ctx, e)
	if err != nil { /* 500: Stripe sends it again */ }
	// Store sub against sub.Metadata["org"].
}
if strings.HasPrefix(e.Type, "invoice.") || e.IsSubscription() {
	customer, err := e.CustomerID()
	if err != nil { /* 400 */ }
	since, err := c.UnpaidSince(ctx, customer)
	if err != nil { /* 500 */ }
	// Store since against the customer: when the oldest invoice it owes was due.
}
if e.Type == "customer.updated" {
	cus, err := c.RefreshCustomer(ctx, e)
	if err != nil { /* 500 */ }
	// Store cus.HasPaymentMethod(), to ask an owner for a card before an invoice fails.
}
```

Getting paid and access are separate. Stripe collects: it invoices, retries a card, and
chases an invoice past its due date. Its subscription status says how that is going. What
a customer may do while behind on paying is the host's decision, by its terms for that
customer, so a request is checked against what was stored:

```go
if !sub.Live() { // canceled, paused, or its first payment expired: no plan
	return entitlement.Standing{Stage: string(sub.Status), Block: entitlement.BlockEntitlement}.Check(access)
}
st := org.Terms.At(org.UnpaidSince, now).Waive(now, org.Waivers...)
return st.Check(access) // nil, or an *entitlement.Denial
```

`org.Terms` is an `entitlement.Policy`. It is usually the product's default, but it can be
longer for a customer on sixty-day terms, or empty for one that is never cut off. A
waiver from the CRM keeps a customer working while a renewal is agreed. A customer who
pays in cash, by cheque or by bank transfer is recorded with `MarkPaidOutOfBand`, and
Stripe then treats the invoice as paid.

In Stripe's "Manage failed payments for subscriptions", for when all retries for a payment
fail, set:

- the subscription status to leave the subscription past due, so that Stripe never ends a
  customer on its own schedule;
- the invoice status to leave the invoice past due, never to mark it uncollectible.
  `UnpaidSince` counts only open invoices: marking one uncollectible is how a host forgives
  a debt, as Kill Bill's write-off is, so Stripe doing it would forgive it silently and lift
  the lock.

A stage with `entitlement.BlockBilling`, such as a lock, stops charges accruing while it
lasts (Kill Bill's blockBilling). Nothing does that automatically: on each change of
standing, and in the job at `Standing.Next`, the host compares what it stored with what the
standing wants, and pauses or resumes collection:

```go
hold := st.Blocks(entitlement.BlockBilling)
if hold != (sub.CollectionPause == stripe.PauseVoid) {
	sub, err = c.SetCollectionPaused(ctx, sub.ID, stripe.CollectionParams{
		Paused: hold, IdempotencyKey: fmt.Sprintf("collection:%s:%t", job.ID, hold),
	})
}
```

While paused, each invoice the subscription raises is voided and its status stays as it
was. The invoice from before the pause stays open, Stripe keeps retrying it, and paying it
is what ends the lock; the host then resumes collection.

A seat added mid-period is charged with the next invoice (`ProrateNextInvoice`), not as a
payment of its own, whose card fee could be most of a prorated seat. If that invoice is
not paid, the host's terms decide what follows.

`stripe.Retryable(err)` says whether a failed call may be made again, unchanged, and done
only once: it follows Stripe's `Stripe-Should-Retry` header, and never says yes to a change
Stripe may already have made under no idempotency key.

Each event is a poke, and what is stored is the subscription as Stripe has it now. Stripe
delivers late, twice and out of order, and an event's `created` is in whole seconds, so
two events can't always be ordered. Refreshing makes all of that end at the current state,
and a missed event is made good by the next. `Event.Subscription` reads the snapshot an
event carries, for logging what it said.

Stripe owns the status, and moves it like this ([Subscription
statuses](https://docs.stripe.com/billing/subscriptions/overview)):

| From | To | `Live` |
| --- | --- | --- |
| `incomplete` | `active`, `incomplete_expired` | yes, owing its first invoice |
| `trialing` | `active`, `past_due`, `canceled`, `paused` | yes |
| `active` | `past_due`, `canceled` | yes |
| `past_due` | `active`, `unpaid`, `canceled` | yes, owing |
| `unpaid` | `active`, `canceled` | yes, owing |
| `paused` | `active`, `canceled` | no |
| `canceled`, `incomplete_expired` | — | no |

`Subscription.Standing`, which read access from the status, is deprecated: it cut a
customer off on Stripe's retry schedule.

The host does not check moves: whatever Stripe says it is, it is.

The package receives nothing itself: `Parse` takes the body and the header, however they
arrived. A host that does the work in a job queue calls `Parse` in its handler, before
queueing, because a signature goes stale after five minutes and Stripe should get a 400
for a bad one. It queues `e.SubscriptionID()`, deduplicated while queued, and the job
calls `GetSubscription`: five events about one subscription make one fetch.

## Adyen

Adyen takes payments and runs no subscriptions, so the host keeps each tenant's card id
and the day it is paid until, and charges when that day comes:

```go
c := &adyen.Client{APIKey: key, MerchantAccount: "Acme_ECOM", BaseURL: adyen.LiveURL(prefix)}

p, err := c.Charge(ctx, adyen.ChargeParams{
	ShopperReference: "org:" + org.ID, StoredPaymentMethodID: org.CardID,
	Reference: invoice.ID, Amount: adyen.Amount{Currency: "GBP", Value: 2500},
	ReturnURL: returnURL,
	// This attempt at this invoice: an unanswered attempt is sent again with its key,
	// and charging again after a refusal is a new attempt.
	IdempotencyKey: fmt.Sprintf("charge:%s:%d", invoice.ID, attempt),
})
switch {
case err == nil: // paid: move PaidUntil on a period
case errors.Is(err, adyen.ErrPending): // wait for the AUTHORISATION notification
case adyen.Retryable(err): // send the same attempt again later
default: // not paid, and a *adyen.Refusal says why: charge again on the host's schedule
}
```

Only an authorised charge returns a nil error. While a tenant is unpaid, its standing
comes from `entitlement.Policy.At(org.PaidUntil, now)`, as for a tenant invoiced by hand.

`Webhook.Parse` verifies each notification's HMAC signature against the endpoint's keys
and refuses a batch with any bad one. Adyen's notifications carry no time they were
signed, so there is no window against replays: the host counts each notification once,
keyed by its PSP reference, event code and success, and keeps the endpoint behind HTTPS
and basic authentication.

## Entitlement

Each product keeps what its plans include. What it shares is how billing's state reaches
the access check, and how a refusal looks.

```go
// From when the tenant's oldest unpaid invoice was due: stripe.Client.UnpaidSince, or the
// host's own record for a tenant invoiced by hand.
st := entitlement.Policy{
	{Name: entitlement.StageGrace},
	{Name: entitlement.StageReadOnly, After: 7 * day, Block: entitlement.BlockWrites | entitlement.BlockChange},
	{Name: entitlement.StageLocked, After: 37 * day, Block: entitlement.BlockWrites | entitlement.BlockChange |
		entitlement.BlockEntitlement | entitlement.BlockBilling},
}.At(studio.UnpaidSince, time.Now())

access := entitlement.Write
switch {
case isPlanChange(r): // a new plan, subscription, add-on or seats
	access = entitlement.Change
case r.Method == http.MethodGet:
	access = entitlement.Read
}
if err := st.Check(access); err != nil {
	return err // an *entitlement.Denial
}
if !plan.Includes("gift-cards") {
	return entitlement.Feature("gift-cards")
}
if members >= plan.MaxMembers {
	return entitlement.Limit("members", plan.MaxMembers, members)
}
```

A standing is worked out when it is asked for, never stored, so it cannot go stale. What
should happen as a stage begins, such as an email saying the account is now read-only, is
a job scheduled for `Standing.Next`, which works the standing out again when it runs.

A waiver lifts blocks until a time, such as a grant from the CRM that keeps a tenant out
of a lock while its renewal is agreed. The host stores it, with who granted it and why,
and applies it as it works the standing out:

```go
st = st.Waive(time.Now(), studio.Waivers...) // e.g. {Lifts: entitlement.BlockWrites, Until: agreedBy}
```

A waiver always ends: one with a zero `Until` lifts nothing. While one applies, the
standing keeps its stage, says what was lifted in `Waived`, and its `Next` is no later
than the waiver's end. A free month is not a waiver: it is a coupon or a moved trial end
in Stripe, or a paid-until date moved on a month by the host.

The blocks follow Kill Bill's blocking states, and keep their values from release to
release, so a host may store them, such as in a waiver:

| Ours | Kill Bill | Meaning |
| --- | --- | --- |
| `BlockWrites` | — | Read-only: the tenant may read, and write nothing. `Write` is refused. |
| `BlockEntitlement` | `blockEntitlement` | The paid plan grants nothing. `Read` and `Write` are refused. |
| `BlockChange` | `blockChange` | No new plan, subscription or add-on, and no change to one. `Change` is refused. |
| `BlockBilling` | `blockBilling` | No charges accrue for the period. No request is refused: the host pauses collection. |

The stage names `StageGrace`, `StageReadOnly` and `StageLocked` are shared by every
product. The lock above is Kill Bill's `disableEntitlementAndChangesBlocked` with our
writes and billing blocked too, and a waiver that lifts every block is its
`OVERDUE_ENFORCEMENT_OFF`, except that a waiver always ends.

None of the bits does anything by itself: `Allows` and `Check` answer for an access, and
the host acts on `BlockBilling`. The bits are orthogonal, as Kill Bill's are, so
`BlockEntitlement` alone leaves a `Change` allowed: the tenant of a canceled subscription
can take out another. Paying, the portal and its card flow, and cancelling are not an
`Access`, and no standing refuses them, since they are how a tenant gets out of one.
`BlockChanges` and `BlockPlan` are deprecated names for `BlockWrites` and
`BlockEntitlement`; `BlockChange`, singular, is the billing-change block.

`Check` treats a blocked entitlement as a locked account and refuses even reads; a product
with a free plan to fall back to asks `Blocks(entitlement.BlockEntitlement)` first and checks
the free plan's limits instead. A `Denial` is an error and an `http.Handler`, written as the
RFC 9457 problem that [mayi](https://github.com/shutthegoatup/mayi) defines for its reason.
Find one in an error chain with `errors.AsType[*entitlement.Denial](err)`:

```json
{"type": "https://shutthegoatup.com/mayi/problems/quota", "title": "Limit reached",
 "status": 403, "quota": {"name": "members", "used": 5, "hardLimit": 5}}
```

| Made by | `type` ends in | Facts |
| --- | --- | --- |
| `Standing.Check` | `standing` | `standing.stage` |
| `entitlement.Feature` | `entitlement` | `entitlement.feature` |
| `entitlement.Limit` | `quota` | `quota.name`, `quota.used`, `quota.hardLimit` |

The status is 403 for all three, as it is for what the caller's role does not allow: RFC
9110 reserves 402. A client tells them apart by the problem's `type`. It offers an upgrade
or a payment for these, and says "ask an admin" for a role.

A denial carries facts only. Which plan to move to, what it costs and where to pay are the
product's to show, and `Detail` is for a sentence in its own words. A denial made without
a fact its reason needs, such as a standing whose stage has no name, is a plain 403 of
type `about:blank`, so name every stage that blocks.

## Prices

Prices live in Stripe, not here. A price that is free for the first few units, such as
"free for up to 5 users, then £5 a user a month", is a graduated tiered price with a first
tier of 5 units at £0. Send the whole quantity, and Stripe charges for the units past the
first tier.

## API version

Every request's `Stripe-Version` header is `stripe.APIVersion`, unless `Client.Version`
says otherwise. A webhook endpoint has its own
version, set when it is created; create it with the same one. Subscription events from an
endpoint on a version before basil still decode, because the period end is read from the
subscription when the item does not carry it.
