// Package billing is the part of charging for a product that is the same whichever product
// it is: Stripe Billing customers, single-price subscriptions and their quantity, the
// customer portal, invoices, and the webhooks that say what happened to them.
//
// What a customer may do with what they pay for — plans, tiers, limits — is each
// product's own, and stays there; package entitlement is the shape of its answer. So does
// storage: the package keeps nothing, and a host records the [Subscription] values it is
// given against its own tenant.
//
//	c := &billing.Client{APIKey: key}
//	customer, err := c.CreateCustomer(ctx, billing.CustomerParams{Name: org.Name, IdempotencyKey: org.ID})
//	sub, err := c.CreateSubscription(ctx, billing.SubscriptionParams{
//		Customer: customer, Price: priceID, Quantity: seats,
//		Metadata: map[string]string{"org": org.ID}, IdempotencyKey: subscriptionID,
//	})
//
// Stripe owns a subscription's status, and the host stores a copy. Its webhook handler takes
// each event as a poke: it verifies it, then stores the subscription as Stripe has it now, so
// that events delivered late, twice or out of order all end at the current state.
//
//	e, err := hook.Parse(body, r.Header.Get("Stripe-Signature"))
//	if err != nil {
//		return err // 400: Stripe will send it again
//	}
//	if e.IsSubscription() {
//		sub, err := c.Refresh(ctx, e)
//		if errors.Is(err, billing.ErrNotOneItem) {
//			// Sending it again won't change that, but the stored copy is now stale: say so.
//			log.Printf("subscription %s: %v", e.ID, err)
//			return nil // 200
//		}
//		if err != nil {
//			return err // 500: Stripe will send it again
//		}
//		store(sub.Metadata["org"], sub)
//	}
//
// and a request is checked against what was stored:
//
//	err := stored.Standing().Check(entitlement.Write) // nil, or an *entitlement.Denial
//
// Prices are configured in Stripe. A price that is free for the first few units and paid
// after, such as five free seats, is a graduated tiered price, and the host sends the
// whole quantity.
package billing
