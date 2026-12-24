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

// StageActive is the stage of a standing that blocks nothing because nothing is owed.
const StageActive = "active"

// Access is what a request does with a tenant's data.
type Access uint8

// Write is the zero Access, so an Access left unset is checked as strictly as it can be.
const (
	// Write changes something.
	Write Access = iota
	// Read leaves everything as it was.
	Read
)

// Standing is where a tenant's billing stands at a moment. Its zero value blocks nothing.
type Standing struct {
	// Stage names it, such as "active", "grace" or "read_only". A client may show it.
	Stage string
	Block Block
	// Next is when the next stage starts, if one is due without anything being paid, and
	// zero otherwise. It is when to schedule what should happen as that stage begins.
	Next time.Time
	// Waived is what a [Waiver] lifted: blocks the stage has that do not apply now.
	Waived Block
}

// Blocks reports whether any of b is blocked.
func (s Standing) Blocks(b Block) bool { return s.Block&b != 0 }

// Allows reports whether a request is allowed: a write needs changes unblocked, and any
// request needs the plan unblocked.
func (s Standing) Allows(a Access) bool {
	if s.Blocks(BlockPlan) {
		return false
	}
	return a == Read || !s.Blocks(BlockChanges)
}

// Check is [Standing.Allows] as an error: nil, or a [Denial] for the stage.
func (s Standing) Check(a Access) error {
	if s.Allows(a) {
		return nil
	}
	return &Denial{Reason: ReasonStanding, Stage: s.Stage}
}

// Waiver lifts some of a standing's blocks until a time, such as keeping a tenant out of a
// lock while its renewal is agreed. It always ends, since one that did not would be
// access given away and forgotten: a waiver with a zero Until lifts nothing. The host
// stores who granted it and why.
type Waiver struct {
	Lifts Block
	Until time.Time
}

// Waive returns s with what the waivers lift, of those not ended at now, removed from its
// blocks and recorded in Waived. Next is no later than the end of a waiver that lifted
// something, so the standing is worked out again by the time a block returns.
func (s Standing) Waive(now time.Time, waivers ...Waiver) Standing {
	for _, w := range waivers {
		lifted := s.Block & w.Lifts
		if lifted == 0 || !now.Before(w.Until) {
			continue
		}
		s.Block &^= lifted
		s.Waived |= lifted
		if s.Next.IsZero() || w.Until.Before(s.Next) {
			s.Next = w.Until
		}
	}
	return s
}

// Stage is one step of a [Policy]: from After past the due date, its blocks apply.
type Stage struct {
	Name  string
	After time.Duration
	Block Block
}

// Policy is what happens to a tenant that has not paid by its due date, one stage after
// another. Before the first stage the tenant's stage is [StageActive]. Of two stages with
// the same After, the later in the policy applies.
//
//	entitlement.Policy{
//		{Name: "grace", After: 0},
//		{Name: "read_only", After: 7 * day, Block: entitlement.BlockChanges},
//		{Name: "locked", After: 37 * day, Block: entitlement.BlockChanges | entitlement.BlockPlan},
//	}
type Policy []Stage

// At returns the standing, at now, of a tenant whose payment fell due at due. A zero due
// means nothing is owed.
func (p Policy) At(due, now time.Time) Standing {
	st := Standing{Stage: StageActive}
	if due.IsZero() {
		return st
	}
	for _, stage := range p.ordered() {
		start := due.Add(stage.After)
		if now.Before(start) {
			st.Next = start
			return st
		}
		st = Standing{Stage: stage.Name, Block: stage.Block}
	}
	return st
}

func (p Policy) ordered() Policy {
	return slices.SortedStableFunc(slices.Values(p), func(a, b Stage) int { return cmp.Compare(a.After, b.After) })
}
