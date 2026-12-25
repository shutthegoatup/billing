// Package entitlement is how a product says what a tenant's billing allows now, and how it
// refuses what it does not.
//
// A [Standing] is what billing blocks, as bits that follow Kill Bill's blocking states:
//
//	Block             Kill Bill         Meaning
//	BlockWrites       (none)            read-only: reads allowed, writes refused
//	BlockEntitlement  blockEntitlement  the paid plan grants nothing: reads and writes refused
//	BlockChange       blockChange       no new plan, subscription or add-on, and no change to one
//	BlockBilling      blockBilling      nothing accrues for the period: the host pauses collection
//
// None of them acts by itself. [Standing.Allows] refuses the [Access] each covers, and
// BlockBilling refuses nothing: the host reconciles its provider with it, such as with
// [github.com/shutthegoatup/billing/stripe.Client.SetCollectionPaused]. Paying, a link to
// pay or update a card, and cancelling are never refused.
//
// A standing comes from a [Policy] of stages after an unpaid due date, such as one
// [github.com/shutthegoatup/billing/stripe.Client.UnpaidSince] reads, or the host's own
// record for a tenant invoiced by hand. The stages share the names [StageGrace],
// [StageReadOnly] and [StageLocked] across products.
//
// A [Waiver] lifts some of those blocks until a time, such as a grant from the CRM that
// keeps a tenant out of a lock while its renewal is agreed: [Standing.Waive] applies it.
// One that lifts every block is Kill Bill's OVERDUE_ENFORCEMENT_OFF, except that it ends.
//
// [Standing.Check] treats a blocked entitlement as a locked account and refuses even reads.
// A product with a free plan to fall back to asks [Standing.Blocks] for [BlockEntitlement]
// first, and checks what the free plan allows instead.
//
// What each plan includes stays in the product. When the product refuses a request because
// of the plan, its standing or a limit, it returns a [Denial], which every product writes
// the same way: the RFC 9457 problem that [mayi] defines for the reason, with status 403
// and the facts a client needs to choose what to show.
//
//	if err := standing.Check(entitlement.Write); err != nil {
//		return err
//	}
//	...
//	if d, ok := errors.AsType[*entitlement.Denial](err); ok {
//		d.ServeHTTP(w, r)
//	}
//
// [mayi]: https://github.com/shutthegoatup/mayi
package entitlement
