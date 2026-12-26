package entitlement

import (
	"cmp"
	"slices"
	"time"
)

// Block is what billing stops a tenant doing. The bits follow Kill Bill's blocking states
// (blockEntitlement, blockChange, blockBilling), plus BlockWrites, which Kill Bill has no
// equivalent of. Their values are stable, so a host may store them, such as in a waiver.
//
// None of them does anything by itself. [Standing.Allows] answers for the bits about
// access; BlockBilling refuses no request and is the host's to act on, such as with
// [github.com/shutthegoatup/billing/stripe.Client.SetCollectionPaused].
type Block uint8

const (
	// BlockWrites makes the tenant read-only: it may read what it has, and change nothing.
	BlockWrites Block = 1 << iota
	// BlockEntitlement stops the paid plan granting anything (Kill Bill's
	// blockEntitlement), so even reads are refused.
	BlockEntitlement
	// BlockChange refuses a billing change (Kill Bill's blockChange): no new subscription
	// or add-on, and no change of plan or quantity. Not to be confused with the deprecated
	// BlockChanges, which is BlockWrites.
	BlockChange
	// BlockBilling stops charges accruing for the blocked period (Kill Bill's
	// blockBilling). It refuses no request: the host stops collection while it is set.
	BlockBilling
)

const (
	// BlockChanges is BlockWrites.
	//
	// Deprecated: use [BlockWrites]. Its name read as "billing changes", which is now
	// [BlockChange].
	BlockChanges = BlockWrites
	// BlockPlan is BlockEntitlement.
	//
	// Deprecated: use [BlockEntitlement], Kill Bill's name for it.
	BlockPlan = BlockEntitlement
)

// The canonical names of a standing's stages. [StageActive] is the stage before a
// [Policy]'s first; the others are names for a policy's stages that every product shares,
// so a client can tell them apart without knowing the product.
const (
	// StageActive blocks nothing because nothing is owed.
	StageActive = "active"
	// StageGrace is owing, with nothing blocked yet.
	StageGrace = "grace"
	// StageReadOnly is usually BlockWrites | BlockChange.
	StageReadOnly = "read_only"
	// StageLocked is usually every block: Kill Bill's disableEntitlementAndChangesBlocked,
	// with BlockWrites and BlockBilling.
	StageLocked = "locked"
)

// Access is what a request does. Paying, a link to pay or to update a card, and cancelling
// are never an Access: no standing refuses them, since they are how a tenant gets out of
// one.
type Access uint8

// Write is the zero Access, so an Access left unset is checked as strictly as it can be.
const (
	// Write changes the tenant's data.
	Write Access = iota
	// Read leaves everything as it was.
	Read
	// Change takes out or changes a plan, subscription or add-on, such as an upgrade or
	// more seats. A request that also writes data checks Write as well.
	Change
)

// Standing is where a tenant's billing stands at a moment. Its zero value blocks nothing.
type Standing struct {
	// Stage names it, such as [StageActive], [StageGrace] or [StageReadOnly]. A client may
	// show it, and a refusal carries it, so a standing that blocks needs one.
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

// Allows reports whether a request is allowed. BlockEntitlement refuses a Read and a
// Write, BlockWrites a Write, and BlockChange a Change. The bits are orthogonal, as Kill
// Bill's are: BlockEntitlement alone leaves a Change allowed, so that a tenant whose
// subscription has ended can take out another, and a locked stage that should refuse one
// sets BlockChange too. An Access this package does not define is refused by any of them.
func (s Standing) Allows(a Access) bool {
	switch a {
	case Read:
		return !s.Blocks(BlockEntitlement)
	case Write:
		return !s.Blocks(BlockEntitlement | BlockWrites)
	case Change:
		return !s.Blocks(BlockChange)
	default:
		return !s.Blocks(BlockEntitlement | BlockWrites | BlockChange)
	}
}

// Check is [Standing.Allows] as an error: nil, or a [Denial] for the stage. A standing
// whose Stage is empty or not UTF-8 has no name to give a client, so its refusal is a
// plain one.
func (s Standing) Check(a Access) error {
	if s.Allows(a) {
		return nil
	}
	if !named(s.Stage) {
		return &Denial{}
	}
	return &Denial{reason: ReasonStanding, name: s.Stage}
}

// Waiver lifts some of a standing's blocks until a time, such as keeping a tenant out of a
// lock while its renewal is agreed. It always ends, since one that did not would be
// access given away and forgotten: a waiver with a zero Until lifts nothing. The host
// stores who granted it and why. One that lifts every block is Kill Bill's
// OVERDUE_ENFORCEMENT_OFF, except that it ends.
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
//		{Name: entitlement.StageGrace},
//		{Name: entitlement.StageReadOnly, After: 7 * day, Block: entitlement.BlockWrites | entitlement.BlockChange},
//		{Name: entitlement.StageLocked, After: 37 * day, Block: entitlement.BlockWrites | entitlement.BlockChange |
//			entitlement.BlockEntitlement | entitlement.BlockBilling},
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
