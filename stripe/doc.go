// Package stripe is a Stripe Billing client: customers, single-price subscriptions and
// their quantity, the customer portal, invoices, and the webhooks that say what happened to
// them. Stripe runs the billing engine — renewals, proration, invoices, payment retries — and
// the host keeps a copy of each subscription's state.
//
// What a customer may do with what they pay for — plans, tiers, limits — is each
// product's own, and stays there; package entitlement is the shape of its answer. So does
// storage: the package keeps nothing, and a host records the [Subscription] values it is
// given against its own tenant.
//
//	c := &stripe.Client{APIKey: key}
//	customer, err := c.CreateCustomer(ctx, stripe.CustomerParams{Name: org.Name, IdempotencyKey: org.ID})
//	sub, err := c.CreateSubscription(ctx, stripe.SubscriptionParams{
//		CustomerID: customer, PriceID: priceID, Quantity: seats,
//		Metadata: map[string]string{"org": org.ID}, IdempotencyKey: attemptID,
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
//		if err != nil {
//			return err // 500: Stripe will send it again
//		}
//		store(sub.Metadata["org"], sub)
//	}
//
// Getting paid and access are separate. Stripe collects, and its subscription status says
// how collecting is going. What a tenant may do while behind on paying is the host's terms
// for it: an [entitlement.Policy] measured from when its oldest unpaid invoice was due,
// which [Client.UnpaidSince] reads and the host stores on every invoice event. A request is
// then checked against what was stored:
//
//	if !sub.Live() {
//		return entitlement.Standing{Stage: string(sub.Status), Block: entitlement.BlockEntitlement}.Check(access)
//	}
//	return org.Terms.At(org.UnpaidSince, now).Waive(now, org.Waivers...).Check(access)
//
// Only an open invoice is owed: marking one uncollectible forgives it, so Stripe must leave
// an invoice past due when its retries run out, never mark it uncollectible.
//
// A standing that has [entitlement.BlockBilling] stops charges accruing: on each change of
// standing, and at its Next, the host compares [Subscription.CollectionPause] with what the
// standing wants and calls [Client.SetCollectionPaused] when they differ. Nothing does it
// automatically.
//
// A tenant that pays outside Stripe, in cash or by bank transfer, is recorded with
// [Client.MarkPaidOutOfBand].
//
// Prices are configured in Stripe. A price that is free for the first few units and paid
// after, such as five free seats, is a graduated tiered price, and the host sends the
// whole quantity.
package stripe
