package entitlement

import (
	"math/rand/v2"
	"testing"
	"time"
)

func randomPolicy(r *rand.Rand) Policy {
	p := make(Policy, r.IntN(5))
	for i := range p {
		p[i] = Stage{
			Name:  string(rune('a' + i)),
			After: time.Duration(r.IntN(60)) * day,
			Block: Block(r.IntN(16)),
		}
	}
	return p
}

// A policy whose blocks only add up stage after stage never unblocks with time, and
// Next is always the moment the standing next changes.
func TestPolicyAtProperties(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	due := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for range 2000 {
		p := randomPolicy(r)
		ordered := p.ordered()
		for i := 1; i < len(ordered); i++ {
			ordered[i].Block |= ordered[i-1].Block
		}
		var prev Standing
		for h := -48; h < 70*24; h += 7 {
			now := due.Add(time.Duration(h) * time.Hour)
			st := ordered.At(due, now)
			if prev.Block&^st.Block != 0 {
				t.Fatalf("%v: at %s %+v unblocked %+v", ordered, now, st, prev)
			}
			if !st.Next.IsZero() {
				if !st.Next.After(now) {
					t.Fatalf("%v: at %s Next %s is not ahead", ordered, now, st.Next)
				}
				if before := ordered.At(due, st.Next.Add(-time.Nanosecond)); before.Stage != st.Stage {
					t.Fatalf("%v: the stage changed before Next", ordered)
				}
				if after := ordered.At(due, st.Next); after.Stage == st.Stage && after.Block == st.Block {
					t.Fatalf("%v: nothing changed at Next %s", ordered, st.Next)
				}
			}
			prev = st
		}
	}
}

func FuzzPolicyAt(f *testing.F) {
	f.Add(int64(0), int64(7), int64(37), uint8(1), uint8(3), int64(10))
	f.Fuzz(func(t *testing.T, a, b, c int64, blockB, blockC uint8, now int64) {
		p := Policy{
			{Name: "a", After: time.Duration(a) * time.Hour},
			{Name: "b", After: time.Duration(b) * time.Hour, Block: Block(blockB)},
			{Name: "c", After: time.Duration(c) * time.Hour, Block: Block(blockC)},
		}
		due := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		st := p.At(due, due.Add(time.Duration(now)*time.Hour))
		if st.Stage == "" {
			t.Fatal("no stage")
		}
		if !st.Next.IsZero() && !st.Next.After(due.Add(time.Duration(now)*time.Hour)) {
			t.Fatal("Next is not ahead")
		}
		_ = st.Check(Write)
	})
}

// A waiver never adds a block, lifts only what it names, and once it has ended leaves the
// standing as it was.
func TestWaiveProperties(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for range 5000 {
		st := Standing{Stage: "s", Block: Block(r.IntN(16))}
		if r.IntN(2) == 0 {
			st.Next = now.Add(time.Duration(r.IntN(100)+1) * time.Hour)
		}
		w := Waiver{Lifts: Block(r.IntN(16)), Until: now.Add(time.Duration(r.IntN(200)-50) * time.Hour)}
		got := st.Waive(now, w)
		if got.Block&^st.Block != 0 || st.Block&^got.Block&^w.Lifts != 0 || got.Block|got.Waived != st.Block {
			t.Fatalf("%+v waived by %+v is %+v", st, w, got)
		}
		if !got.Next.IsZero() && !got.Next.After(now) {
			t.Fatalf("%+v waived by %+v has Next %v, not after now", st, w, got.Next)
		}
		if ended := st.Waive(w.Until, w); ended.Block != st.Block {
			t.Fatalf("%+v at the end of %+v is %+v", st, w, ended)
		}
	}
}
