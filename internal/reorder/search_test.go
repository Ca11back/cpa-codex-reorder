package reorder

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func searchInput() PickInput {
	return PickInput{Search: true, Scope: "one", SessionID: "thread", Model: "model", Candidates: cands("A", "B")}
}

func TestSearchIndependentOfChatAndWindow(t *testing.T) {
	e, c := newTestEngine(t, nil)
	in := searchInput()
	chat := PickInput{Scope: in.Scope, SessionID: "codex:thread", Candidates: cands("B")}
	e.Pick(chat)
	s := e.sessions[SessionKey(in.Scope, chat.SessionID)]
	before := *s
	b := e.accounts["B"]
	// A completed chat without an open weekly window.
	b.ProvisionalOpenAt = time.Time{}
	b.pendingCount = 0
	b.WeeklyIdleAt = c.Now()
	last := b.lastChatPickAt
	c.Advance(time.Minute)
	in.SelectionID = "search"
	if r := e.Pick(in); r.Kind != KindSearch || r.AuthID != "B" {
		t.Fatal(r)
	}
	c.Advance(pendingTTL + time.Second)
	in.Model = "another"
	if r := e.Pick(in); r.Kind != KindSearchSticky || r.AuthID != "B" {
		t.Fatal(r)
	}
	if *s != before || len(e.sessions) != 1 || b.lastChatPickAt != last || b.LastAssignedAt != before.BoundAt || b.Assignments != 1 || b.pendingCount != 0 || !b.ProvisionalOpenAt.IsZero() || b.Uncertain || len(e.selections) != 0 {
		t.Fatalf("search changed chat or quota state: %+v %+v", s, b)
	}
	chat.Candidates = cands("A")
	if r := e.Pick(chat); r.Kind != KindRebind || r.AuthID != "A" {
		t.Fatal(r)
	}
	if r := e.Pick(in); r.Kind != KindSearchSticky || r.AuthID != "B" {
		t.Fatal(r)
	}
	in.Candidates = cands("A")
	if r := e.Pick(in); r.Kind != KindSearchRebind || r.AuthID != "A" {
		t.Fatal(r)
	}
	in.Candidates = cands("B")
	if r := e.Pick(in); r.Kind != KindSearchRebind || r.AuthID != "B" || s.AuthID != "A" {
		t.Fatal(r)
	}
}

func TestSearchScopeTTLAndFallback(t *testing.T) {
	e, c := newTestEngine(t, nil)
	in := searchInput()
	in.Candidates = cands("A")
	e.Pick(in)
	in.Scope = "two"
	in.Candidates = cands("B")
	if r := e.Pick(in); r.Kind != KindSearch || r.AuthID != "B" {
		t.Fatal(r)
	}
	in.Scope = "one"
	in.Candidates = []Candidate{{ID: "A"}, {ID: "B", Priority: 10}}
	c.Advance(e.cfg.SessionTTL - time.Second)
	if r := e.Pick(in); r.Kind != KindSearchSticky || r.AuthID != "A" {
		t.Fatal(r)
	}
	c.Advance(e.cfg.SessionTTL)
	if r := e.Pick(in); r.Kind != KindSearch || r.AuthID != "B" {
		t.Fatal(r)
	}
	if len(e.searches.byKey) != 1 {
		t.Fatal("expired entries retained")
	}
	for _, input := range []PickInput{{Search: true, Scope: "one", Candidates: cands("B")}, {Search: true, SessionID: "thread", Candidates: cands("A")}} {
		if r := e.Pick(input); r.Kind != KindSearch || len(e.searches.byKey) != 1 {
			t.Fatal(r)
		}
	}
	if len(e.sessions) != 0 || !e.accounts["A"].ProvisionalOpenAt.IsZero() || !e.accounts["B"].ProvisionalOpenAt.IsZero() {
		t.Fatal("search opened a chat window")
	}
}

func TestSearchEligibility(t *testing.T) {
	for _, mode := range []string{"drain", "weekly", "short", "missing"} {
		t.Run(mode, func(t *testing.T) {
			e, c := newTestEngine(t, nil)
			in := searchInput()
			in.Candidates = cands("A")
			e.Pick(in)
			in.Candidates = cands("A", "B")
			full := &Window{UsedPercent: 100, ResetAt: c.Now().Add(time.Hour)}
			switch mode {
			case "drain":
				e.SetDraining("A", true)
			case "weekly":
				e.accounts["A"].Weekly = full
			case "short":
				e.accounts["A"].Short = full
			case "missing":
				in.Candidates = cands("B")
			}
			if r := e.Pick(in); r.Kind != KindSearchRebind || r.AuthID != "B" {
				t.Fatal(r)
			}
			e.SetDraining("A", true)
			e.SetDraining("B", true)
			if !e.Pick(in).Rejected {
				t.Fatal("all drained must reject")
			}
		})
	}
}

func TestSearchConcurrentFirstPickAndLRU(t *testing.T) {
	e, _ := newTestEngine(t, nil)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			in := searchInput()
			in.Candidates[i%2].Priority = 100
			e.Pick(in)
		})
	}
	wg.Wait()
	if len(e.decisions) != 1 || e.metrics[0].Picks[KindSearchSticky] != 31 {
		t.Fatal("parallel first picks diverged")
	}
	in := searchInput()
	for i := range maxSearchBindings - 1 {
		in.SessionID = fmt.Sprint(i)
		e.Pick(in)
	}
	e.Pick(searchInput())
	in.SessionID = "overflow"
	e.Pick(in)
	if len(e.searches.byKey) != maxSearchBindings || e.searches.byKey[SessionKey("one", "0")] != nil || e.Pick(searchInput()).Kind != KindSearchSticky {
		t.Fatal("search LRU lost recent binding")
	}
}
