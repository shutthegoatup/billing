// Package adyen takes subscription payments through Adyen's Checkout API: a first payment
// that stores the card, renewals charged to it without the shopper, refunds, the stored
// cards themselves, and the notifications that say what happened.
//
// It is experimental: nothing in it has been run against Adyen, only against its API
// specification.
//
// Adyen takes payments; it runs no subscriptions. So the host is the billing engine. It
// keeps, for each tenant, the card's id and the day it is paid until, and charges when
// that day comes:
//
//	p, err := c.Charge(ctx, adyen.ChargeParams{
//		ShopperReference: "org:" + org.ID, StoredPaymentMethodID: org.CardID,
//		Reference: invoice.ID, Amount: adyen.Amount{Currency: "GBP", Value: 2500},
//		ReturnURL: returnURL, IdempotencyKey: fmt.Sprintf("charge:%s:%d", invoice.ID, attempt),
//	})
//
// An authorised charge moves the paid-until day on a period. A [*Refusal] leaves it, and
// the host charges again on its own schedule, each time as a new attempt. While it is
// unpaid, the tenant's standing comes from the day it was paid until, through an
// entitlement.Policy, the same as for a tenant invoiced by hand:
//
//	st := policy.At(org.PaidUntil, time.Now())
//
// Proration, invoices, tax and the emails that ask a shopper for a new card are the host's
// too, or a billing engine's in front of this package.
package adyen
