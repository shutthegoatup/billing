// Package billing is the part of charging for a product that is the same whichever product
// it is: Stripe Billing customers, single-price subscriptions and their quantity, the
// customer portal, invoices, and the webhooks that say what happened to them.
//
// What a customer may do with what they pay for — plans, tiers, limits — is each
// product's own, and stays there; package entitlement is the shape of its answer. So does storage: the package keeps nothing, and a host
// records the [Subscription] values it is given against its own tenant.
//
//	c := &billing.Client{APIKey: key}
//	customer, err := c.CreateCustomer(ctx, billing.NewCustomer{Name: org.Name, IdempotencyKey: org.ID})
//	sub, err := c.CreateSubscription(ctx, billing.NewSubscription{
//		Customer: customer, Price: priceID, Quantity: seats,
//		Metadata: map[string]string{"org": org.ID}, IdempotencyKey: subscriptionID,
//	})
//
// A webhook handler verifies and reads each event, and keeps the newest state it has seen:
//
//	e, err := hook.Parse(body, r.Header.Get("Stripe-Signature"))
//	if e.IsSubscription() {
//		sub, err := e.Subscription()
//		// store sub if e.Created is after the last event stored for sub.ID
//	}
//	err = sub.Standing().Check(writes) // nil, or an entitlement.Denial
//
// Prices are configured in Stripe. A price that is free for the first few units and paid
// after, such as five free seats, is a graduated tiered price, and the host sends the
// whole quantity.
package billing
