# billing

[![Go Reference](https://pkg.go.dev/badge/github.com/shutthegoatup/billing.svg)](https://pkg.go.dev/github.com/shutthegoatup/billing)
[![CI](https://github.com/shutthegoatup/billing/actions/workflows/ci.yml/badge.svg)](https://github.com/shutthegoatup/billing/actions/workflows/ci.yml)

The Stripe Billing side of charging for a product, for Go.

- Customers, and subscriptions to one price in some quantity: create, change the quantity
  with the proration you choose, cancel now or at the period's end.
- The customer portal, or only its card-update flow.
- A subscription's invoices, a page at a time.
- Webhooks: signature checks with replay protection and rolled secrets, and subscription
  events read whichever side of Stripe's 2025-03-31.basil change the endpoint is on.
- `entitlement`: what a tenant's billing blocks now (nothing, changes, or the plan), from a
  Stripe subscription or from stages after an unpaid due date; and one 402 problem for every
  request refused because of the plan, its standing or a limit.
- No dependencies beyond the standard library. Every request is pinned to one Stripe API
  version (`billing.APIVersion`).

What a subscription buys — plans, tiers, limits, seats — and where it is stored stay in
the product. The package keeps nothing.

Status: v0.x. The API may change between minor versions until v1.

## Install

```sh
go get github.com/shutthegoatup/billing
```

Go 1.27 or later.

## Use

```go
c := &billing.Client{APIKey: os.Getenv("STRIPE_SECRET_KEY")}

customer, err := c.CreateCustomer(ctx, billing.NewCustomer{
	Name: org.Name, Email: owner.Email, IdempotencyKey: "org:" + org.ID,
})
sub, err := c.CreateSubscription(ctx, billing.NewSubscription{
	Customer: customer, Price: seatPrice, Quantity: members,
	Metadata:       map[string]string{"org": org.ID},
	IdempotencyKey: "subscription:" + org.ID,
})

// A member joins.
sub, err = c.SetQuantity(ctx, sub, members+1, billing.ProrateNextInvoice,
	"membership:"+membership.ID+":joined")
```

In the webhook handler:

```go
hook := billing.Webhook{Secrets: []string{os.Getenv("STRIPE_WEBHOOK_SECRET")}}

e, err := hook.Parse(body, r.Header.Get("Stripe-Signature"))
if err != nil { /* 400 */ }
if e.IsSubscription() {
	sub, err := e.Subscription()
	// Stripe does not deliver in order: store sub only if e.Created is newer than
	// the last event stored for sub.ID.
}
```

## Entitlement

Each product keeps what its plans include. What it shares is how billing's state reaches
the access check, and how a refusal looks.

```go
// From Stripe, or for a tenant invoiced by hand, from stages after the due date.
st := sub.Standing()
st = entitlement.Policy{
	{Name: "grace"},
	{Name: "read_only", After: 7 * day, Block: entitlement.BlockChanges},
	{Name: "locked", After: 37 * day, Block: entitlement.BlockChanges | entitlement.BlockPlan},
}.At(studio.RenewalDue, time.Now())

if err := st.Check(r.Method != http.MethodGet); err != nil {
	return err // an *entitlement.Denial
}
if !plan.Includes("gift-cards") {
	return entitlement.Feature("gift-cards", "pro")
}
if members >= plan.MaxMembers {
	return entitlement.Limit("members", plan.MaxMembers, members)
}
```

`BlockPlan` means the paid plan grants nothing; the product decides whether that is its
free plan or a locked account. A `Denial` is an error and an `http.Handler`, written as an
RFC 9457 problem with status 402:

```json
{"type": "https://shutthegoatup.com/problems/not-entitled", "title": "Not entitled",
 "status": 402, "detail": "your plan's members limit of 5 is reached",
 "reason": "limit", "feature": "members", "limit": 5, "used": 5,
 "upgrade_url": "https://app.example/billing"}
```

402 is for what paying would allow. Keep 403 for what the caller's role does not allow:
the client offers an upgrade for one and says "ask an admin" for the other.

## Prices

Prices live in Stripe, not here. A price that is free for the first few units, such as
"free for up to 5 users, then £5 a user a month", is a graduated tiered price with a first
tier of 5 units at £0. Send the whole quantity, and Stripe charges for the units past the
first tier.

## API version

Every request's `Stripe-Version` header is `billing.APIVersion`, unless `Client.Version`
says otherwise. A webhook endpoint has its own
version, set when it is created; create it with the same one. Subscription events from an
endpoint on a version before basil still decode, because the period end is read from the
subscription when the item does not carry it.
