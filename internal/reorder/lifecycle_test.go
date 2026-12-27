package reorder

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestPendingQuotaLifecycle(t *testing.T) {
	e, c := newTestEngine(t, func(cfg *Config) { cfg.Warmup.Enabled = true; cfg.Warmup.DelayMin = 0; cfg.Warmup.DelayMax = 0 })
	e.SetRand(func(int64) int64 { return 0 })
	route := func(id string) { e.Pick(PickInput{Candidates: cands("A"), SelectionID: id, SessionID: id}) }
	fail := func(id string) {
		e.HandleUsage(UsageInput{AuthID: "A", SelectionID: id, Failed: true, StatusCode: 503})
	}
	route("one")
	route("two")
	fail("one")
	fail("one")
	if weeklyState(t, e, "A").WeeklyState != WeeklyProvisional {
		t.Fatal("failure canceled a concurrent request")
	}
	fail("two")
	if a := weeklyState(t, e, "A"); a.WeeklyState != WeeklyUnknown || a.RemainingPercent == 100 {
		t.Fatal(a)
	}
	if e.WarmupTick(allow("A")) != nil {
		t.Fatal("unknown triggered opening")
	}

	e.ApplyProbe("A", ProbeResult{WeeklyIdle: true}, c.Now())
	route("three")
	fail("three")
	if weeklyState(t, e, "A").WeeklyState != WeeklyIdle {
		t.Fatal("failed attempt must restore confirmed idle")
	}
	route("four")
	c.Advance(pendingTTL + time.Second)
	if weeklyState(t, e, "A").WeeklyState != WeeklyUnknown || e.WarmupTick(allow("A")) != nil {
		t.Fatal("unobserved result is not evidence of an idle window")
	}
	route("five")
	seedWeekly(e, "A", c.Now().Add(time.Hour), 17)
	fail("four")
	fail("five")
	if a := weeklyState(t, e, "A"); a.WeeklyState != WeeklyOpen || a.Weekly.UsedPercent != 17 {
		t.Fatal(a)
	}
}

func TestOldResponsesCannotResurrectClearedWindows(t *testing.T) {
	e, c := newTestEngine(t, nil)
	old := mustParse(t, usageBody(5, 100, 22, 60000), t0)
	c.Advance(time.Minute)
	e.ApplyProbe("A", ProbeResult{WeeklyIdle: true, ShortIdle: true}, c.Now())
	e.ApplyProbe("A", old, t0)
	e.HandleUsage(UsageInput{AuthID: "A", At: t0, Headers: weeklyHeaders(t0.Add(weekLength), 50)})
	a := weeklyState(t, e, "A")
	if a.WeeklyState != WeeklyIdle || a.ShortState != ShortStateIdle || !a.LastProbeAt.Equal(c.Now()) {
		t.Fatal(a)
	}
}

func TestDrainPreservesOnlyExistingBindings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	e, c := newTestEngine(t, func(cfg *Config) { cfg.StatePath = path })
	pick(t, e, "original", "A")
	pick(t, e, "elsewhere", "C")
	e.SetDraining("A", true)
	if err := e.SaveState(); err != nil {
		t.Fatal(err)
	}
	restored := NewEngine(e.Config())
	restored.SetClock(c.Now)
	if err := restored.LoadState(); err != nil {
		t.Fatal(err)
	}
	e = restored
	if pick(t, e, "original", "A", "B").Kind != KindSticky {
		t.Fatal("lost sticky")
	}
	for _, s := range []string{"", "new", "elsewhere"} {
		if pick(t, e, s, "A", "B").AuthID != "B" {
			t.Fatal("selected paused account")
		}
	}
	if r := e.Pick(PickInput{Image: true, Candidates: cands("A", "B")}); r.AuthID != "B" {
		t.Fatal(r)
	}
	if r := e.Pick(PickInput{Candidates: cands("A")}); !r.Rejected {
		t.Fatal("must not delegate to CPA")
	}
	if got := e.Preview(e.Config(), cands("A", "B"), nil).Proposed.Entries; len(got) != 2 || got[0].AuthID == "A" || got[1].AuthID == "A" {
		t.Fatal(got)
	}
	e.ApplyProbe("A", ProbeResult{WeeklyIdle: true}, c.Now())
	if err := e.CheckBatchWarmup("A"); err != ErrDraining {
		t.Fatal(err)
	}
	e.SetDraining("A", false)
	if pick(t, e, "resume", "A").AuthID != "A" {
		t.Fatal("not resumed")
	}
}

func TestGlobalAccessFailureDoesNotSpendAttempts(t *testing.T) {
	e, c, _ := warmupEngine(t, nil)
	seedWeekly(e, "A", t0.Add(time.Minute), 0)
	c.Advance(12 * time.Minute)
	job := e.WarmupTick(allow("A"))
	if job == nil {
		t.Fatal("expected due job")
	}
	e.RecordAccess(e.Config(), errors.New("HTTP 401"))
	e.ReadyWarmup(job, true)
	a := weeklyState(t, e, "A")
	if e.AccessBlocked() == "" || e.WarmupWanted() || a.WarmupToday != 0 || a.WarmupPending || a.WarmupPlanAt.After(c.Now()) {
		t.Fatal(a)
	}
	c.Advance(16 * time.Minute)
	job = e.WarmupTick(allow("A"))
	if job == nil {
		t.Fatal("lost due job after backoff")
	}
	e.RecordAccess(e.Config(), nil)
	if !e.ReadyWarmup(job, false) {
		t.Fatal("still paused")
	}
	e.FinishWarmup(job, 200, "")
	if weeklyState(t, e, "A").WarmupLastResult != WarmupSent {
		t.Fatal("2xx is not a confirmed window")
	}
	seedWeekly(e, "A", c.Now().Add(weekLength), 0)
	if weeklyState(t, e, "A").WarmupLastResult != WarmupConfirmed {
		t.Fatal("confirmation not recorded")
	}
}

func TestActivityAndWindowHistoryPersistAndExpire(t *testing.T) {
	e, c := newTestEngine(t, func(cfg *Config) {
		cfg.StatePath = filepath.Join(t.TempDir(), "state.json")
		cfg.PlanMultipliers = map[string]float64{"A": 10}
	})
	for range 13 {
		seedWeekly(e, "A", c.Now().Add(30*time.Minute), 70)
		c.Advance(2 * time.Hour)
		e.CloseEndedWindows()
		e.CloseEndedWindows()
	}
	pick(t, e, "session", "A")
	pick(t, e, "session", "A")
	pick(t, e, "session", "B")
	e.HandleUsage(UsageInput{AuthID: "A", Failed: true, StatusCode: 503})
	e.DiscardStats()
	if err := e.SaveState(); err != nil {
		t.Fatal(err)
	}
	restored := NewEngine(e.Config())
	restored.SetClock(c.Now)
	if err := restored.LoadState(); err != nil {
		t.Fatal(err)
	}
	h := weeklyState(t, restored, "A").History
	if len(h) != 12 || !h[11].Trusted || h[11].Unused != 300 || h[11].Reason != "expired" {
		t.Fatal(h)
	}
	a := restored.Snapshot(nil, nil).Activity
	if a.Picks[KindSticky] != 1 || a.Rules[decidedOnly] != 1 || a.Moves["missing"] != 1 || a.Failures["503"] != 1 {
		t.Fatal(a)
	}
	c.Advance(25 * time.Hour)
	if a := restored.Snapshot(nil, nil).Activity; a.Usage != 0 || len(a.Picks) > 0 {
		t.Fatal(a)
	}
	seedWeekly(restored, "A", c.Now().Add(3*time.Hour), 10)
	c.Advance(4 * time.Hour)
	restored.CloseEndedWindows()
	if h := weeklyState(t, restored, "A").History; h[11].Reason != "stale" || h[11].Trusted {
		t.Fatal(h)
	}
}

// The quota endpoint rounds a just-started window to exactly the same 0% /
// full duration as an idle account. The usage callback may race the probe.
func TestOpeningAtZeroSurvivesAmbiguousProbe(t *testing.T) {
	for _, order := range []string{"headers before finish", "headers during probe", "headers after probe"} {
		t.Run(order, func(t *testing.T) {
			e, c, events := warmupEngine(t, func(w *WarmupConfig) { w.DelayMin = 0; w.DelayMax = 0 })
			idle := mustParse(t, usageBody(0, 18000, 0, 604800), c.Now())
			e.ApplyProbe("A", idle, c.Now())
			job, err := e.StartVerifiedWarmup("A", c.Now())
			if err != nil {
				t.Fatal(err)
			}
			started := c.Now()
			headers := weeklyHeaders(started.Add(weekLength), 0)
			headers["X-Codex-Primary-Used-Percent"] = []string{"0"}
			headers["X-Codex-Primary-Window-Minutes"] = []string{"300"}
			delete(headers, "X-Codex-Primary-Reset-At")
			headers["X-Codex-Primary-Reset-After-Seconds"] = []string{"18000"}
			usage := func() { e.HandleUsage(UsageInput{Provider: ProviderCodex, AuthID: "A", At: started, Headers: headers}) }
			if order == "headers before finish" {
				usage()
			}
			e.FinishWarmup(job, 200, "")
			c.Advance(time.Second)
			at := c.Now()
			if order == "headers during probe" {
				usage()
			}
			e.ApplyProbe("A", mustParse(t, usageBody(0, 17999, 0, 604799), at), at)
			if order == "headers after probe" {
				if v := weeklyState(t, e, "A"); v.WeeklyState != WeeklyProvisional || !v.WarmupPending {
					t.Errorf("unconfirmed window: %s pending=%v", v.WeeklyState, v.WarmupPending)
				}
				usage()
			}
			v := weeklyState(t, e, "A")
			if v.WeeklyState != WeeklyOpen || v.ShortState != ShortStateOpen || v.WarmupLastResult != WarmupConfirmed || v.WarmupPending || len(windowEnds(*events)) != 0 {
				t.Fatalf("weekly=%s short=%s result=%s ends=%d", v.WeeklyState, v.ShortState, v.WarmupLastResult, len(windowEnds(*events)))
			}
			c.Advance(10 * time.Minute)
			if e.WarmupTick(allow("A")) != nil || e.CheckBatchWarmup("A") != ErrWindowRunning {
				t.Fatal("duplicate opening allowed")
			}
			// A real reset later must still work.
			e.ApplyProbe("A", mustParse(t, usageBody(0, 18000, 0, 604800), c.Now()), c.Now())
			if v = weeklyState(t, e, "A"); v.WeeklyState != WeeklyIdle || v.ShortState != ShortStateIdle || len(windowEnds(*events)) != 1 {
				t.Fatal("real reset blocked")
			}
		})
	}
}

func TestMissingWarmupEvidenceInvalidatesPreflight(t *testing.T) {
	e, c, _ := warmupEngine(t, func(w *WarmupConfig) { w.DelayMin = 0; w.DelayMax = 0 })
	idle := mustParse(t, usageBody(0, 18000, 0, 604800), c.Now())
	e.ApplyProbe("A", idle, c.Now())
	job, err := e.StartVerifiedWarmup("A", c.Now())
	if err != nil {
		t.Fatal(err)
	}
	e.FinishWarmup(job, 200, "")
	c.Advance(5 * time.Second)
	e.ApplyProbe("A", idle, c.Now())
	if !errors.Is(e.CheckBatchWarmup("A"), ErrWarmupBusy) || !e.ProbeInfo("A").DataAt.IsZero() {
		t.Fatal("pending opening was repeatable or skipped by refresh")
	}
	c.Advance(3 * time.Minute)
	if e.WarmupTick(allow("A")) != nil || !errors.Is(e.CheckBatchWarmup("A"), ErrWarmupUnconfirmed) || weeklyState(t, e, "A").WeeklyState != WeeklyUnknown {
		t.Fatal("old preflight reused after verification timeout")
	}
	e.ApplyProbe("A", idle, c.Now())
	if err := e.CheckBatchWarmup("A"); err != nil {
		t.Fatal(err)
	}
}
