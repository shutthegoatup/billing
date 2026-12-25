package entitlement

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

// mayiCases is testdata/mayi/decide.json: what mayi 0.1 says a producer decides and
// writes. It is spec/cases/decide.json of github.com/shutthegoatup/mayi at commit 543ea4e.
type mayiCases struct {
	Catalogue []struct {
		Name   string `json:"name"`
		Access string `json:"access"`
	} `json:"catalogue"`
	Cases []struct {
		Name  string `json:"name"`
		Asked struct {
			Action string `json:"action"`
		} `json:"asked"`
		Inputs struct {
			Permitted *bool `json:"permitted"`
			Standing  *struct {
				Stage  string   `json:"stage"`
				Blocks []string `json:"blocks"`
			} `json:"standing"`
		} `json:"inputs"`
		Decision struct {
			Context struct {
				Reason   Reason          `json:"reason"`
				Error    json.RawMessage `json:"error"`
				Standing struct {
					Stage string `json:"stage"`
				} `json:"standing"`
				Entitlement struct {
					Feature string `json:"feature"`
				} `json:"entitlement"`
				Quota struct {
					Name      string `json:"name"`
					Used      int64  `json:"used"`
					HardLimit int64  `json:"hardLimit"`
				} `json:"quota"`
			} `json:"context"`
		} `json:"decision"`
		Problem json.RawMessage `json:"problem"`
	} `json:"cases"`
}

func loadMayiCases(t *testing.T) mayiCases {
	t.Helper()
	file, err := os.ReadFile("testdata/mayi/decide.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases mayiCases
	if err := json.Unmarshal(file, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

func TestADenialIsWrittenAsMayiWritesIt(t *testing.T) {
	written := map[Reason]int{}
	for _, c := range loadMayiCases(t).Cases {
		facts := c.Decision.Context
		var denial error
		switch facts.Reason {
		case ReasonStanding:
			denial = Standing{Stage: facts.Standing.Stage, Block: BlockWrites}.Check(Write)
		case ReasonEntitlement:
			denial = Feature(facts.Entitlement.Feature)
		case ReasonQuota:
			denial = Limit(facts.Quota.Name, facts.Quota.HardLimit, facts.Quota.Used)
		default:
			continue
		}
		// Compacted, not decoded: the members stay in the order mayi wrote them.
		var want bytes.Buffer
		if err := json.Compact(&want, c.Problem); err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		got, err := json.Marshal(denial)
		if err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		if !bytes.Equal(got, want.Bytes()) {
			t.Errorf("%s:\n got %s\nwant %s", c.Name, got, want.Bytes())
		}
		written[facts.Reason]++
	}
	for _, reason := range []Reason{ReasonStanding, ReasonEntitlement, ReasonQuota} {
		if written[reason] == 0 {
			t.Errorf("mayi's cases refuse nothing for %s", reason)
		}
	}
}

func TestAStandingRefusesWhatMayiSaysItBlocks(t *testing.T) {
	blocks := map[string]Block{"writes": BlockWrites, "entitlement": BlockEntitlement, "change": BlockChange, "billing": BlockBilling}
	accesses := map[string]Access{"read": Read, "write": Write, "change": Change}
	cases := loadMayiCases(t)
	accessOf := map[string]string{}
	for _, action := range cases.Catalogue {
		accessOf[action.Name] = action.Access
	}

	type outcome struct {
		access  Access
		refused bool
	}
	seen := map[outcome]bool{}
next:
	for _, c := range cases.Cases {
		access, checked := accesses[accessOf[c.Asked.Action]]
		in := c.Inputs
		// mayi asks about standing only for a person who is permitted, and never for an
		// exempt action, which is no Access here.
		if !checked || in.Permitted == nil || !*in.Permitted || in.Standing == nil {
			continue
		}
		st := Standing{Stage: in.Standing.Stage}
		for _, name := range in.Standing.Blocks {
			block, known := blocks[name]
			if !known {
				// mayi has no answer for a block it does not know. Any other case naming
				// one means the blocks here and there have drifted apart.
				if c.Decision.Context.Error == nil {
					t.Fatalf("%s: no block here is %q", c.Name, name)
				}
				continue next
			}
			st.Block |= block
		}
		refused := st.Check(access) != nil
		if want := c.Decision.Context.Reason == ReasonStanding; refused != want {
			t.Errorf("%s: refused = %v, want %v", c.Name, refused, want)
		}
		seen[outcome{access, refused}] = true
	}
	for _, access := range []Access{Read, Write, Change} {
		if !seen[outcome{access, true}] || !seen[outcome{access, false}] {
			t.Errorf("mayi's cases do not both refuse and allow access %d", access)
		}
	}
}

// read is what a client of mayi's makes of a problem.
type read struct {
	reason      Reason
	detail      string
	name        string // the stage, the feature or the limit
	limit, used int64
}

// readProblem reads body as a client of mayi's would: a problem that is one of mayi's
// with exactly its facts, or a plain about:blank refusal, which has no reason. Any other
// body fails the test.
func readProblem(t *testing.T, body []byte) read {
	t.Helper()
	var p struct {
		Type     *string `json:"type"`
		Title    *string `json:"title"`
		Status   *int    `json:"status"`
		Detail   string  `json:"detail"`
		Standing *struct {
			Stage string `json:"stage"`
		} `json:"standing"`
		Entitlement *struct {
			Feature string `json:"feature"`
		} `json:"entitlement"`
		Quota *struct {
			Name      string `json:"name"`
			Used      *int64 `json:"used"`
			HardLimit *int64 `json:"hardLimit"`
		} `json:"quota"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	if p.Type == nil || p.Title == nil || p.Status == nil || *p.Status != http.StatusForbidden {
		t.Fatalf("%s: not a 403 problem with a type and a title", body)
	}
	exact := func(n *int64) bool { return n != nil && *n >= 0 && *n <= 1<<53-1 }
	facts := 0
	for _, present := range []bool{p.Standing != nil, p.Entitlement != nil, p.Quota != nil} {
		if present {
			facts++
		}
	}
	const types = "https://shutthegoatup.com/mayi/problems/"
	got := read{detail: p.Detail}
	switch {
	case *p.Type == "about:blank" && *p.Title == "Forbidden" && facts == 0:
	case *p.Type == types+"standing" && *p.Title == "Billing standing does not allow this" &&
		facts == 1 && p.Standing != nil && p.Standing.Stage != "":
		got.reason, got.name = ReasonStanding, p.Standing.Stage
	case *p.Type == types+"entitlement" && *p.Title == "Not included in the plan" &&
		facts == 1 && p.Entitlement != nil && p.Entitlement.Feature != "":
		got.reason, got.name = ReasonEntitlement, p.Entitlement.Feature
	case *p.Type == types+"quota" && *p.Title == "Limit reached" &&
		facts == 1 && p.Quota != nil && p.Quota.Name != "" && exact(p.Quota.Used) && exact(p.Quota.HardLimit):
		got.reason, got.name, got.limit, got.used = ReasonQuota, p.Quota.Name, *p.Quota.HardLimit, *p.Quota.Used
	default:
		t.Fatalf("%s: neither one of mayi's problems with its facts nor a plain refusal", body)
	}
	return got
}

func TestEveryDenialIsAProblemAClientCanRead(t *testing.T) {
	const most = 1<<53 - 1
	cases := map[string]struct {
		denial error
		reason Reason
	}{
		"a standing":                      {Standing{Stage: "read_only", Block: BlockWrites}.Check(Write), ReasonStanding},
		"a standing with no stage":        {Standing{Block: BlockWrites}.Check(Write), ""},
		"a stage that is not UTF-8":       {Standing{Stage: "read\xffonly", Block: BlockWrites}.Check(Write), ""},
		"a feature":                       {Feature("exports"), ReasonEntitlement},
		"a feature with no name":          {Feature(""), ""},
		"a feature that is not UTF-8":     {Feature("exp\xfforts"), ""},
		"a limit":                         {Limit("seats", 5, 5), ReasonQuota},
		"a limit of none":                 {Limit("seats", 0, 0), ReasonQuota},
		"a limit passed":                  {Limit("seats", 5, 8), ReasonQuota},
		"the largest counts":              {Limit("seats", most, most), ReasonQuota},
		"a limit with no name":            {Limit("", 5, 5), ""},
		"a limit that is not UTF-8":       {Limit("se\xffats", 5, 5), ""},
		"a negative limit":                {Limit("seats", -1, 0), ""},
		"a negative use":                  {Limit("seats", 5, -1), ""},
		"a limit too large to stay exact": {Limit("seats", most+1, 0), ""},
		"a use too large to stay exact":   {Limit("seats", 5, most+1), ""},
		"the zero denial":                 {&Denial{}, ""},
	}
	for name, tc := range cases {
		for _, detail := range []string{"", "Ask an owner to add seats."} {
			t.Run(name+"/"+detail, func(t *testing.T) {
				made, ok := errors.AsType[*Denial](tc.denial)
				if !ok {
					t.Fatalf("%v is not a denial", tc.denial)
				}
				d := *made
				d.Detail = detail
				rec := httptest.NewRecorder()
				d.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/members", nil))
				if rec.Code != http.StatusForbidden || rec.Header().Get("Content-Type") != "application/problem+json" {
					t.Errorf("wrote %d %s", rec.Code, rec.Header().Get("Content-Type"))
				}
				// What the host reads back is what the client was sent.
				limit, most, taken := d.Limit()
				held := read{d.Reason(), detail, d.Stage() + d.Feature() + limit, most, taken}
				if got := readProblem(t, rec.Body.Bytes()); got != held || got.reason != tc.reason {
					t.Errorf("wrote %s: read as %+v, held as %+v, want reason %q", rec.Body, got, held, tc.reason)
				}
			})
		}
	}
}

func TestADenialGivesBackOnlyItsOwnFacts(t *testing.T) {
	standing, _ := errors.AsType[*Denial](Standing{Stage: "locked", Block: BlockEntitlement}.Check(Read))
	cases := map[string]struct {
		denial      *Denial
		stage       string
		feature     string
		limit       string
		most, taken int64
	}{
		"a standing": {denial: standing, stage: "locked"},
		"a feature":  {denial: Feature("exports"), feature: "exports"},
		"a limit":    {denial: Limit("seats", 5, 3), limit: "seats", most: 5, taken: 3},
		"plain":      {denial: Limit("", 5, 3)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			limit, most, taken := tc.denial.Limit()
			if tc.denial.Stage() != tc.stage || tc.denial.Feature() != tc.feature ||
				limit != tc.limit || most != tc.most || taken != tc.taken {
				t.Errorf("stage %q, feature %q, limit %q %d %d", tc.denial.Stage(), tc.denial.Feature(), limit, most, taken)
			}
		})
	}
}
