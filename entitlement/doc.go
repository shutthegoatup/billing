// Package entitlement is how a product says what a tenant's billing allows now, and how it
// refuses what it does not.
//
// A [Standing] is what billing blocks: nothing, changes (the tenant may read but not
// write), or the plan itself (it grants nothing, and the product falls back to its free
// plan or locks the tenant out, as it chooses). It comes from a provider, such as
// [github.com/shutthegoatup/billing.Subscription.Standing], or from a [Policy] of stages after an unpaid due date for
// a tenant invoiced by hand.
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
