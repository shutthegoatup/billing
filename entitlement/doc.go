// Package entitlement is how a product says what a tenant's billing allows now, and how it
// refuses what it does not.
//
// A [Standing] is what billing blocks: nothing, changes (the tenant may read but not
// write), or the plan itself (it grants nothing). It comes from a provider, such as
// [github.com/shutthegoatup/billing/stripe.Subscription.Standing], or from a [Policy] of stages
// after an unpaid due date for a tenant invoiced by hand.
//
// A [Waiver] lifts some of those blocks until a time, such as a grant from the CRM that
// keeps a tenant out of a lock while its renewal is agreed: [Standing.Waive] applies it.
//
// [Standing.Check] treats a blocked plan as a locked account and refuses even reads. A
// product with a free plan to fall back to asks [Standing.Blocks] for [BlockPlan] first,
// and checks what the free plan allows instead.
//
// What each plan includes stays in the product. When the product refuses a request because
// of the plan, its standing or a limit, it returns a [Denial], which every product writes
// the same way: 402 Payment Required, as an RFC 9457 problem a client can act on.
//
//	if err := standing.Check(entitlement.Write); err != nil {
//		return err
//	}
//	...
//	if d, ok := errors.AsType[*entitlement.Denial](err); ok {
//		d.ServeHTTP(w, r)
//	}
package entitlement
