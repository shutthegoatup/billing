package entitlement

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const day = 24 * time.Hour

var invoiced = Policy{
	{Name: "locked", After: 37 * day, Block: BlockChanges | BlockPlan},
	{Name: "grace", After: 0},
	{Name: "read_only", After: 7 * day, Block: BlockChanges},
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
	st := Standing{Stage: "read_only", Block: BlockChanges}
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
	p := Policy{{Name: "grace", After: 0}, {Name: "read_only", After: 0, Block: BlockChanges}}
	due := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if st := p.At(due, due); st.Stage != "read_only" {
		t.Errorf("At = %+v, want read_only", st)
	}
}

func TestAStandingDenialWithNoStageStillReads(t *testing.T) {
	if got := (Standing{Block: BlockPlan}).Check(Read).Error(); strings.Contains(got, "  ") {
		t.Errorf("detail %q", got)
	}
}

func TestAnUnsetAccessIsAWrite(t *testing.T) {
	var unset Access
	if (Standing{Block: BlockChanges}).Allows(unset) {
		t.Error("a read-only standing allows an Access left unset")
	}
}

func TestAWaiverLiftsWhatItNamesUntilItEnds(t *testing.T) {
	due := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	until := due.Add(14 * day)
	keepWriting := Waiver{Lifts: BlockChanges, Until: until}

	st := invoiced.At(due, due.Add(8*day)).Waive(due.Add(8*day), keepWriting)
	if st.Stage != "read_only" || !st.Allows(Write) || st.Waived != BlockChanges || st.Block != 0 || !st.Next.Equal(until) {
		t.Errorf("during the waiver: %+v", st)
	}
	if st := invoiced.At(due, until).Waive(until, keepWriting); st.Allows(Write) || st.Waived != 0 {
		t.Errorf("as the waiver ends: %+v", st)
	}
	locked := invoiced.At(due, due.Add(40*day)).Waive(due.Add(40*day), Waiver{Lifts: BlockChanges, Until: due.Add(60 * day)})
	if locked.Allows(Read) || locked.Block != BlockPlan || locked.Waived != BlockChanges {
		t.Errorf("a waiver of changes lifted the plan block: %+v", locked)
	}
}

func TestAWaiverWithNoEndLiftsNothing(t *testing.T) {
	st := Standing{Stage: "locked", Block: BlockChanges | BlockPlan}
	if got := st.Waive(time.Now(), Waiver{Lifts: BlockChanges | BlockPlan}); got != st {
		t.Errorf("Waive = %+v", got)
	}
}

func TestAWaiverThatLiftsNothingLeavesNext(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st := Standing{Stage: "grace", Next: now.Add(7 * day)}
	if got := st.Waive(now, Waiver{Lifts: BlockChanges, Until: now.Add(day)}); got != st {
		t.Errorf("Waive = %+v", got)
	}
}

func TestNextIsTheSoonerOfTheStageAndTheWaiver(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st := Standing{Stage: "read_only", Block: BlockChanges, Next: now.Add(30 * day)}
	if got := st.Waive(now, Waiver{Lifts: BlockChanges, Until: now.Add(40 * day)}); !got.Next.Equal(now.Add(30 * day)) {
		t.Errorf("a later waiver moved Next: %+v", got)
	}
	if got := st.Waive(now, Waiver{Lifts: BlockChanges, Until: now.Add(5 * day)}); !got.Next.Equal(now.Add(5 * day)) {
		t.Errorf("a sooner waiver did not move Next: %+v", got)
	}
}

func TestWaiversTogether(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st := Standing{Stage: "locked", Block: BlockChanges | BlockPlan}
	got := st.Waive(now,
		Waiver{Lifts: BlockChanges | BlockPlan, Until: now.Add(-day)},
		Waiver{Lifts: BlockPlan, Until: now.Add(10 * day)},
		Waiver{Lifts: BlockChanges, Until: now.Add(3 * day)},
	)
	if got.Block != 0 || got.Waived != BlockChanges|BlockPlan || !got.Next.Equal(now.Add(3*day)) || got.Check(Write) != nil {
		t.Errorf("Waive = %+v", got)
	}
}
