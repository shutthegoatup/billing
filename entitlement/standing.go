// Package entitlement is how a product says what a tenant's billing allows now, and how it
// refuses what it does not.
//
// A [Standing] is what billing blocks: nothing, changes (the tenant may read but not
// write), or the plan itself (it grants nothing, and the product falls back to its free
// plan or locks the tenant out, as it chooses). It comes from a provider, such as
// billing.Subscription.Standing, or from a [Policy] of stages after an unpaid due date for
// a tenant invoiced by hand.
//
// What each plan includes stays in the product. When the product refuses a request because
// of the plan, its standing or a limit, it returns a [Denial], which every product writes
// the same way: 402 Payment Required, as an RFC 9457 problem a client can act on.
package entitlement

import (
	"cmp"
	"slices"
	"time"
)

// Block is what billing stops a tenant doing.
type Block uint8

const (
	// BlockChanges leaves the tenant able to read what it has, and nothing more.
	BlockChanges Block = 1 << iota
	// BlockPlan stops the plan granting anything.
	BlockPlan
)

// Standing is where a tenant's billing stands at a moment.
type Standing struct {
	// Stage names it, such as "active", "grace" or "read_only". A client may show it.
	Stage string
	Block Block
	// Next is when the next stage starts, if one is due without anything being paid.
	Next *time.Time
}

// Active is a standing that blocks nothing.
var Active = Standing{Stage: "active"}

// Blocks reports whether b is blocked.
func (s Standing) Blocks(b Block) bool { return s.Block&b != 0 }

// Allows reports whether a request is allowed: one that changes something needs
// changes unblocked, and any needs the plan unblocked.
func (s Standing) Allows(writes bool) bool {
	if s.Blocks(BlockPlan) {
		return false
	}
	return !writes || !s.Blocks(BlockChanges)
}

// Check is [Standing.Allows] as an error: nil, or a [Denial] for the stage.
func (s Standing) Check(writes bool) error {
	if s.Allows(writes) {
		return nil
	}
	return &Denial{Reason: ReasonStanding, Stage: s.Stage}
}

// Stage is one step of a [Policy]: from After past the due date, its blocks apply.
type Stage struct {
	Name  string
	After time.Duration
	Block Block
}

// Policy is what happens to a tenant that has not paid by its due date, one stage after
// another. Before the first stage the tenant is [Active].
//
//	entitlement.Policy{
//		{Name: "grace", After: 0},
//		{Name: "read_only", After: 7 * day, Block: entitlement.BlockChanges},
//		{Name: "locked", After: 37 * day, Block: entitlement.BlockChanges | entitlement.BlockPlan},
//	}
type Policy []Stage

// At is the standing of a tenant whose payment fell due at due, at now. A zero due means
// nothing is owed.
func (p Policy) At(due, now time.Time) Standing {
	if due.IsZero() {
		return Active
	}
	st := Active
	for _, stage := range p.ordered() {
		start := due.Add(stage.After)
		if now.Before(start) {
			st.Next = &start
			return st
		}
		st = Standing{Stage: stage.Name, Block: stage.Block}
	}
	return st
}

func (p Policy) ordered() Policy {
	return slices.SortedStableFunc(slices.Values(p), func(a, b Stage) int { return cmp.Compare(a.After, b.After) })
}
