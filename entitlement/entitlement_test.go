package entitlement

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const day = 24 * time.Hour

var invoiced = Policy{
	{Name: "locked", After: 37 * day, Block: BlockWrites | BlockEntitlement},
	{Name: "grace", After: 0},
	{Name: "read_only", After: 7 * day, Block: BlockWrites},
}

func TestPolicyAt(t *testing.T) {
	due := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		now        time.Time
		stage      string
		reads      bool
		writes     bool
		next       time.Time
		hasNoStage bool
	}{
		{now: due.Add(-time.Second), stage: "active", reads: true, writes: true, next: due},
		{now: due, stage: "grace", reads: true, writes: true, next: due.Add(7 * day)},
		{now: due.Add(7*day - time.Second), stage: "grace", reads: true, writes: true, next: due.Add(7 * day)},
		{now: due.Add(7 * day), stage: "read_only", reads: true, writes: false, next: due.Add(37 * day)},
		{now: due.Add(37 * day), stage: "locked", reads: false, writes: false, hasNoStage: true},
	}
	for _, tc := range cases {
		t.Run(tc.now.Sub(due).String(), func(t *testing.T) {
			st := invoiced.At(due, tc.now)
			if st.Stage != tc.stage || st.Allows(Read) != tc.reads || st.Allows(Write) != tc.writes {
				t.Errorf("At = %+v", st)
			}
			switch {
			case tc.hasNoStage && !st.Next.IsZero():
				t.Errorf("Next = %v after the last stage", st.Next)
			case !tc.hasNoStage && (st.Next.IsZero() || !st.Next.Equal(tc.next)):
				t.Errorf("Next = %v, want %v", st.Next, tc.next)
			}
		})
	}
}

func TestNothingOwedIsActive(t *testing.T) {
	if st := invoiced.At(time.Time{}, time.Now()); st.Stage != "active" || st.Block != 0 {
		t.Errorf("At = %+v", st)
	}
}

func TestCheckNamesTheStage(t *testing.T) {
	st := Standing{Stage: "read_only", Block: BlockWrites}
	if err := st.Check(Read); err != nil {
		t.Errorf("a read was refused: %v", err)
	}
	d, ok := errors.AsType[*Denial](fmt.Errorf("creating a workspace: %w", st.Check(Write)))
	if !ok || d.Reason != ReasonStanding || d.Stage != "read_only" {
		t.Errorf("denial %+v", d)
	}
}

func TestDenialIsAProblem(t *testing.T) {
	d := Limit("members", 5, 5)
	d.Required, d.UpgradeURL = "team", "https://app.example/billing"
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/members", nil))

	if rec.Code != http.StatusPaymentRequired || rec.Header().Get("Content-Type") != "application/problem+json" {
		t.Errorf("wrote %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"type": ProblemType, "title": "Not entitled", "status": 402.0,
		"detail": "your plan's members limit of 5 is reached",
		"reason": "limit", "feature": "members", "required": "team", "limit": 5.0, "used": 5.0,
		"upgrade_url": "https://app.example/billing",
	}
	if len(got) != len(want) {
		t.Errorf("problem %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
}

func TestDetail(t *testing.T) {
	cases := map[string]*Denial{
		"gift-cards needs the pro plan":           Feature("gift-cards", "pro"),
		"exports is not included in your plan":    Feature("exports", ""),
		"your account is locked until it is paid": {Reason: ReasonStanding, Stage: "locked"},
		"a sentence of the host's own":            {Reason: ReasonFeature, Detail: "a sentence of the host's own"},
	}
	for want, d := range cases {
		t.Run(want, func(t *testing.T) {
			if got := d.Error(); got != want {
				t.Errorf("Error = %q, want %q", got, want)
			}
		})
	}
}

func TestDetailWithoutTheNumbers(t *testing.T) {
	cases := map[string]*Denial{
		"your plan's seats limit is reached": {Reason: ReasonLimit, Feature: "seats"},
		"not included in your plan":          {},
	}
	for want, d := range cases {
		t.Run(want, func(t *testing.T) {
			if got := d.Error(); got != want {
				t.Errorf("Error = %q, want %q", got, want)
			}
		})
	}
}

func TestADenialMarshalsAsAProblemHoweverItIsHeld(t *testing.T) {
	d := Limit("members", 5, 5)
	byValue, err := json.Marshal(*d)
	if err != nil {
		t.Fatal(err)
	}
	inStruct, err := json.Marshal(struct{ Error Denial }{*d})
	if err != nil {
		t.Fatal(err)
	}
	byPointer, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if string(byValue) != string(byPointer) || !strings.Contains(string(inStruct), string(byPointer)) {
		t.Errorf("by value %s, in a struct %s, by pointer %s", byValue, inStruct, byPointer)
	}
	if null, err := json.Marshal((*Denial)(nil)); err != nil || string(null) != "null" {
		t.Errorf("a nil denial marshals as %s, %v", null, err)
	}
}

func TestOfStagesWithTheSameAfterTheLaterApplies(t *testing.T) {
	p := Policy{{Name: "grace", After: 0}, {Name: "read_only", After: 0, Block: BlockWrites}}
	due := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if st := p.At(due, due); st.Stage != "read_only" {
		t.Errorf("At = %+v, want read_only", st)
	}
}

func TestAStandingDenialWithNoStageStillReads(t *testing.T) {
	if got := (Standing{Block: BlockEntitlement}).Check(Read).Error(); strings.Contains(got, "  ") {
		t.Errorf("detail %q", got)
	}
}

func TestAnUnsetAccessIsAWrite(t *testing.T) {
	var unset Access
	if (Standing{Block: BlockWrites}).Allows(unset) {
		t.Error("a read-only standing allows an Access left unset")
	}
}

func TestAWaiverLiftsWhatItNamesUntilItEnds(t *testing.T) {
	due := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	until := due.Add(14 * day)
	keepWriting := Waiver{Lifts: BlockWrites, Until: until}

	st := invoiced.At(due, due.Add(8*day)).Waive(due.Add(8*day), keepWriting)
	if st.Stage != "read_only" || !st.Allows(Write) || st.Waived != BlockWrites || st.Block != 0 || !st.Next.Equal(until) {
		t.Errorf("during the waiver: %+v", st)
	}
	if st := invoiced.At(due, until).Waive(until, keepWriting); st.Allows(Write) || st.Waived != 0 {
		t.Errorf("as the waiver ends: %+v", st)
	}
	locked := invoiced.At(due, due.Add(40*day)).Waive(due.Add(40*day), Waiver{Lifts: BlockWrites, Until: due.Add(60 * day)})
	if locked.Allows(Read) || locked.Block != BlockEntitlement || locked.Waived != BlockWrites {
		t.Errorf("a waiver of changes lifted the plan block: %+v", locked)
	}
}

func TestAWaiverWithNoEndLiftsNothing(t *testing.T) {
	st := Standing{Stage: "locked", Block: BlockWrites | BlockEntitlement}
	if got := st.Waive(time.Now(), Waiver{Lifts: BlockWrites | BlockEntitlement}); got != st {
		t.Errorf("Waive = %+v", got)
	}
}

func TestAWaiverThatLiftsNothingLeavesNext(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st := Standing{Stage: "grace", Next: now.Add(7 * day)}
	if got := st.Waive(now, Waiver{Lifts: BlockWrites, Until: now.Add(day)}); got != st {
		t.Errorf("Waive = %+v", got)
	}
}

func TestNextIsTheSoonerOfTheStageAndTheWaiver(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st := Standing{Stage: "read_only", Block: BlockWrites, Next: now.Add(30 * day)}
	if got := st.Waive(now, Waiver{Lifts: BlockWrites, Until: now.Add(40 * day)}); !got.Next.Equal(now.Add(30 * day)) {
		t.Errorf("a later waiver moved Next: %+v", got)
	}
	if got := st.Waive(now, Waiver{Lifts: BlockWrites, Until: now.Add(5 * day)}); !got.Next.Equal(now.Add(5 * day)) {
		t.Errorf("a sooner waiver did not move Next: %+v", got)
	}
}

func TestWaiversTogether(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st := Standing{Stage: "locked", Block: BlockWrites | BlockEntitlement}
	got := st.Waive(now,
		Waiver{Lifts: BlockWrites | BlockEntitlement, Until: now.Add(-day)},
		Waiver{Lifts: BlockEntitlement, Until: now.Add(10 * day)},
		Waiver{Lifts: BlockWrites, Until: now.Add(3 * day)},
	)
	if got.Block != 0 || got.Waived != BlockWrites|BlockEntitlement || !got.Next.Equal(now.Add(3*day)) || got.Check(Write) != nil {
		t.Errorf("Waive = %+v", got)
	}
}

func TestAllows(t *testing.T) {
	const other Access = 200
	refused := map[Block][]Access{
		0:                         {},
		BlockWrites:               {Write, other},
		BlockEntitlement:          {Read, Write, other},
		BlockChange:               {Change, other},
		BlockBilling:              {},
		BlockWrites | BlockChange: {Write, Change, other},
		BlockWrites | BlockChange | BlockEntitlement | BlockBilling: {Read, Write, Change, other},
	}
	for b, want := range refused {
		for _, a := range []Access{Read, Write, Change, other} {
			st := Standing{Stage: "s", Block: b}
			if got := st.Allows(a); got == slices.Contains(want, a) {
				t.Errorf("Block %04b allows Access %d = %v", b, a, got)
			}
			if (st.Check(a) == nil) != st.Allows(a) {
				t.Errorf("Block %04b: Check(%d) disagrees with Allows", b, a)
			}
		}
	}
	// Every combination: each Access is refused by its own bits and by no other.
	refusedBy := map[Access]Block{
		Read: BlockEntitlement, Write: BlockEntitlement | BlockWrites, Change: BlockChange,
		other: BlockEntitlement | BlockWrites | BlockChange,
	}
	for b := range Block(16) {
		for a, by := range refusedBy {
			if got := (Standing{Block: b}).Allows(a); got != (b&by == 0) {
				t.Errorf("Block %04b allows Access %d = %v", b, a, got)
			}
		}
	}
}

func TestTheDeprecatedNamesKeepTheirValues(t *testing.T) {
	if BlockChanges != BlockWrites || BlockPlan != BlockEntitlement || BlockWrites != 1 || BlockEntitlement != 2 {
		t.Errorf("BlockChanges %d, BlockPlan %d, BlockWrites %d, BlockEntitlement %d", BlockChanges, BlockPlan, BlockWrites, BlockEntitlement)
	}
	if BlockChange != 4 || BlockBilling != 8 {
		t.Errorf("BlockChange %d, BlockBilling %d", BlockChange, BlockBilling)
	}
}

func TestAWaiverLiftsTheNewBlocks(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	locked := Standing{Stage: StageLocked, Block: BlockWrites | BlockChange | BlockEntitlement | BlockBilling}

	renewing := locked.Waive(now, Waiver{Lifts: BlockChange, Until: now.Add(day)})
	if !renewing.Allows(Change) || renewing.Allows(Read) || !renewing.Blocks(BlockBilling) || renewing.Waived != BlockChange {
		t.Errorf("a waiver of changes: %+v", renewing)
	}
	off := locked.Waive(now, Waiver{Lifts: ^Block(0), Until: now.Add(day)})
	if off.Block != 0 || off.Waived != locked.Block || !off.Next.Equal(now.Add(day)) {
		t.Errorf("a waiver of everything: %+v", off)
	}
}
