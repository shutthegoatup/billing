package entitlement_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/shutthegoatup/billing/entitlement"
)

func ExamplePolicy_At() {
	const day = 24 * time.Hour
	invoiced := entitlement.Policy{
		{Name: entitlement.StageGrace},
		{Name: entitlement.StageReadOnly, After: 7 * day, Block: entitlement.BlockWrites | entitlement.BlockChange},
		{Name: entitlement.StageLocked, After: 37 * day, Block: entitlement.BlockWrites | entitlement.BlockChange |
			entitlement.BlockEntitlement | entitlement.BlockBilling},
	}
	due := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for _, days := range []int{-1, 0, 7, 37} {
		st := invoiced.At(due, due.Add(time.Duration(days)*day))
		next := "-"
		if !st.Next.IsZero() {
			next = st.Next.Format(time.DateOnly)
		}
		fmt.Printf("day %3d: %-9s reads %-5v writes %-5v changes %-5v billing %-5v next %s\n", days, st.Stage,
			st.Allows(entitlement.Read), st.Allows(entitlement.Write), st.Allows(entitlement.Change), !st.Blocks(entitlement.BlockBilling), next)
	}
	// Output:
	// day  -1: active    reads true  writes true  changes true  billing true  next 2026-03-01
	// day   0: grace     reads true  writes true  changes true  billing true  next 2026-03-08
	// day   7: read_only reads true  writes false changes false billing true  next 2026-04-07
	// day  37: locked    reads false writes false changes false billing false next -
}

func ExampleDenial() {
	createWorkspace := func(workspaces, limit int64) error {
		if workspaces >= limit {
			return entitlement.Limit("workspaces", limit, workspaces)
		}
		return nil
	}

	err := fmt.Errorf("creating a workspace: %w", createWorkspace(3, 3))
	if d, ok := errors.AsType[*entitlement.Denial](err); ok {
		rec := httptest.NewRecorder()
		d.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/workspaces", nil))
		fmt.Println(rec.Code, rec.Header().Get("Content-Type"))
		fmt.Println(rec.Body.String())
	}
	// Output:
	// 402 application/problem+json
	// {"type":"https://shutthegoatup.com/problems/not-entitled","title":"Not entitled","status":402,"detail":"your plan's workspaces limit of 3 is reached","reason":"limit","feature":"workspaces","limit":3,"used":3}
}

func ExampleStanding_Check() {
	readOnly := entitlement.Standing{Stage: entitlement.StageReadOnly, Block: entitlement.BlockWrites}
	fmt.Println(readOnly.Check(entitlement.Read))

	err := readOnly.Check(entitlement.Write)
	d, ok := errors.AsType[*entitlement.Denial](err)
	fmt.Println(ok, d.Reason, err)
	// Output:
	// <nil>
	// true standing your account is read_only until it is paid
}

func ExampleStanding_Waive() {
	const day = 24 * time.Hour
	now := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	readOnly := entitlement.Standing{Stage: "read_only", Block: entitlement.BlockWrites}

	// Granted from the CRM while the renewal is agreed, and stored by the host with who
	// granted it and why.
	agreed := entitlement.Waiver{Lifts: entitlement.BlockWrites, Until: now.Add(14 * day)}

	st := readOnly.Waive(now, agreed)
	fmt.Println(st.Stage, st.Allows(entitlement.Write), st.Next.Format(time.DateOnly))
	// Output: read_only true 2026-03-24
}
