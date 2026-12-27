package reorder

import (
	cryptorand "crypto/rand"
	"errors"
	"math/rand/v2"
	"time"
)

// KindWarmup marks the scheduler pick of a window-opening request.
const KindWarmup = "warmup"

// EventWarmup: one window-opening attempt.
const EventWarmup = "warmup"

// Warmup results stored per account and logged.
const (
	WarmupConfirmed = "confirmed"
	WarmupSent      = "sent"       // request answered 2xx
	WarmupFailed    = "failed"     // request failed; planned again for the next day
	WarmupNotOpened = "not_opened" // sent, but no running weekly window showed up afterwards
	// legacyWarmupDryRun was stored by 0.6.0/0.6.1 dry runs (removed in 0.6.2).
	legacyWarmupDryRun = "dry_run"
)

const (
	// warmupVerifyAfter is when a sent request without a visible window counts as not opened.
	warmupVerifyAfter = 3 * time.Minute
	// warmupLateWindow caps the random offset when a plan is moved to the start
	// of the next allowed hours.
	warmupLateWindow = time.Hour
)

// ErrWindowRunning: a manual opening was asked for an account whose weekly window is running.
var ErrWindowRunning = errors.New("weekly window is already running")

var ErrWarmupBusy = errors.New("window opening is queued, running or awaiting verification")
var ErrDraining = errors.New("账号已暂停新分配")
var ErrWarmupExhausted = errors.New("account quota is exhausted")
var ErrWarmupUnconfirmed = errors.New("the latest quota check did not confirm an idle weekly window")

// WarmupJob is one window-opening request the plugin has to send.
type WarmupJob struct {
	AuthID string
	// JobToken correlates this attempt with CPA's scheduler callback.
	JobToken        string
	Model           string
	ReasoningEffort string
	Prompt          string
	Manual          bool
	PlanAt          time.Time
	// Period is the start of the unopened period the request is for.
	Period    time.Time
	claimedAt time.Time
}

// WarmupEvent is the log form of an attempt.
type WarmupEvent struct {
	At         time.Time `json:"at"`
	AuthID     string    `json:"auth"`
	Result     string    `json:"result"`
	Manual     bool      `json:"manual,omitempty"`
	Model      string    `json:"model,omitempty"`
	Effort     string    `json:"effort,omitempty"`
	Prompt     string    `json:"prompt,omitempty"`
	HTTPStatus int       `json:"http_status,omitempty"`
	Error      string    `json:"error,omitempty"`
	PlanAt     time.Time `json:"plan_at,omitempty"`
	Period     time.Time `json:"period,omitempty"`
	TodayCount int       `json:"today_count"`
	// AccountToday counts this account's automatic attempts today.
	AccountToday int `json:"account_today,omitempty"`
}

// AccessStatus contains no credentials. A shared preflight failure blocks all attempts.
type AccessStatus struct {
	CheckedAt time.Time `json:"checked_at"`
	Error     string    `json:"error,omitempty"`
	RetryAt   time.Time `json:"retry_at"`
}

func (e *Engine) RecordAccess(cfg Config, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if cfg.WarmupAPIKeyFile != e.cfg.WarmupAPIKeyFile || cfg.WarmupManagementPort != e.cfg.WarmupManagementPort || cfg.Warmup.Model != e.cfg.Warmup.Model {
		return
	}
	now := e.now()
	e.access = AccessStatus{CheckedAt: now}
	if err != nil {
		e.access.Error = err.Error()
		e.access.RetryAt = now.Add(15 * time.Minute)
		e.emitLocked(EventWarmup, map[string]any{"at": logTime(now), "result": "access_blocked", "error": err.Error(), "retry_at": logTime(e.access.RetryAt)})
	}
}

func (e *Engine) AccessBlocked() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.now().Before(e.access.RetryAt) {
		return e.access.Error
	}
	return ""
}

func (a *account) awaitingWarmup(now time.Time) bool {
	return a.WarmupLastResult == WarmupSent && now.Before(a.WarmupLastAt.Add(warmupVerifyAfter))
}

// A preflight "idle" reading cannot establish that a successful opening
// failed. Keep the account out of the opening queue until a fresh observation.
func (a *account) needsWarmupEvidence() bool {
	return (a.WarmupLastResult == WarmupSent || a.WarmupLastResult == WarmupNotOpened) &&
		!a.WeeklyIdleAt.After(a.WarmupLastAt) && (a.Weekly == nil || !a.Weekly.ObservedAt.After(a.WarmupLastAt))
}

func (e *Engine) verifyWarmupLocked(a *account, now time.Time) {
	if a.WarmupLastResult == WarmupSent && now.Sub(a.WarmupLastAt) >= warmupVerifyAfter {
		if a.Weekly.Active(now) && !a.Weekly.ObservedAt.Before(a.WarmupLastAt) && a.Weekly.ObservedAt.Sub(a.WarmupLastAt) <= warmupVerifyAfter {
			a.WarmupLastResult = WarmupConfirmed
			e.dirty = true
			return
		}
		a.WarmupLastResult = WarmupNotOpened
		e.dirty = true
		e.emitLocked(EventWarmup, WarmupEvent{At: logTime(now), AuthID: a.ID, Result: WarmupNotOpened, Period: logTime(a.WarmupFor), TodayCount: e.warmup.Count})
	}
}

type WarmupStatus struct {
	Access        AccessStatus `json:"access"`
	KeyConfigured bool         `json:"key_configured"`
	Today         int          `json:"today"`
	NextAt        time.Time    `json:"next_at,omitempty"`
}

type warmupPersist struct {
	Day    string    `json:"day,omitempty"`
	Count  int       `json:"count,omitempty"`
	NextAt time.Time `json:"next_at,omitempty"`
}

func (e *Engine) randN(n int64) int64 {
	if n <= 0 {
		return 0
	}
	if e.rnd != nil {
		return e.rnd(n)
	}
	return rand.Int64N(n)
}

func (e *Engine) randBetween(lo, hi time.Duration) time.Duration {
	if hi <= lo {
		return lo
	}
	return lo + time.Duration(e.randN(int64(hi-lo)+1))
}

// SetRand replaces the random source (tests only).
func (e *Engine) SetRand(r func(n int64) int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rnd = r
}

// unopenedSince reports whether the account's weekly window is not running and
// a marker for the start of that unopened period.
func (e *Engine) unopenedSince(acc *account, now time.Time) (time.Time, bool) {
	switch rankEntry(e.cfg, acc, nil, now).WeeklyState {
	case WeeklyRefreshed:
		return acc.Weekly.ResetAt, true
	case WeeklyIdle:
		return acc.WeeklyIdleAt, true

	}
	return time.Time{}, false
}

// warmupDay is the calendar day of t in the warmup time zone.
func warmupDay(w WarmupConfig, t time.Time) string {
	return t.In(w.Location).Format("2006-01-02")
}

// warmupToday is how many automatic attempts the account had on day.
func (a *account) warmupToday(day string) int {
	if a.WarmupDay != day {
		return 0
	}
	return a.WarmupDayCount
}

// countWarmup records one automatic attempt on day.
func (a *account) countWarmup(day string) {
	if a.WarmupDay != day {
		a.WarmupDay, a.WarmupDayCount = day, 0
	}
	a.WarmupDayCount++
}

// inWarmupHours reports whether t falls inside the allowed hours.
func inWarmupHours(w WarmupConfig, t time.Time) bool {
	if w.HoursStart == w.HoursEnd {
		return true
	}
	local := t.In(w.Location)
	tod := time.Duration(local.Hour())*time.Hour + time.Duration(local.Minute())*time.Minute + time.Duration(local.Second())*time.Second
	if w.HoursStart < w.HoursEnd {
		return tod >= w.HoursStart && tod < w.HoursEnd
	}
	return tod >= w.HoursStart || tod < w.HoursEnd
}

// nextWarmupStart is the next start of the allowed hours after t.
func nextWarmupStart(w WarmupConfig, t time.Time) time.Time {
	local := t.In(w.Location)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, w.Location)
	start := midnight.Add(w.HoursStart)
	if !start.After(t) {
		start = time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, w.Location).Add(w.HoursStart)
	}
	return start
}

// warmupLength is the length of the allowed hours.
func warmupLength(w WarmupConfig) time.Duration {
	switch {
	case w.HoursStart == w.HoursEnd:
		return 24 * time.Hour
	case w.HoursStart < w.HoursEnd:
		return w.HoursEnd - w.HoursStart
	default:
		return 24*time.Hour - w.HoursStart + w.HoursEnd
	}
}

// planWarmupLocked moves t into the allowed hours: unchanged when inside, else
// the next start plus a random offset (at most an hour, within the hours).
func (e *Engine) planWarmupLocked(t time.Time) time.Time {
	w := e.cfg.Warmup
	if inWarmupHours(w, t) {
		return t
	}
	late := warmupLateWindow
	if l := warmupLength(w); l < late {
		late = l
	}
	return nextWarmupStart(w, t).Add(e.randBetween(0, late-time.Second))
}

// WarmupTick claims one automatic job. All manual requests must first
// establish a fresh idle observation via StartVerifiedWarmup.
func (e *Engine) WarmupTick(allowed map[string]bool) *WarmupJob {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	w := e.cfg.Warmup
	day := warmupDay(w, now)
	if day != e.warmup.Day {
		e.warmup.Day, e.warmup.Count = day, 0
		e.dirty = true
	}
	var due *account
	for id, a := range e.accounts {
		e.verifyWarmupLocked(a, now)
		if !allowed[id] || a.Draining || !w.Enabled || e.cfg.warmupBlockedByOrder() {
			continue
		}
		since, idle := e.unopenedSince(a, now)
		if !idle || a.exhausted(now) {
			continue
		}
		if a.WarmupFor.IsZero() {
			a.WarmupFor = since
			e.dirty = true
		}
		if a.WarmupDoneFor.Equal(a.WarmupFor) || e.pendingWarmup[id] != "" {
			continue
		}
		if a.WarmupPlanAt.IsZero() {
			a.WarmupPlanAt = e.planWarmupLocked(a.WarmupFor.Add(e.randBetween(w.DelayMin, w.DelayMax)))
			e.dirty = true
		}
		if a.WarmupPlanAt.After(now) || a.warmupToday(day) >= w.MaxPerAccountPerDay {
			continue
		}
		if due == nil || a.WarmupPlanAt.Before(due.WarmupPlanAt) || (a.WarmupPlanAt.Equal(due.WarmupPlanAt) && id < due.ID) {
			due = a
		}
	}
	if due == nil || now.Before(e.warmup.NextAt) || now.Before(e.access.RetryAt) {
		return nil
	}
	if !inWarmupHours(w, now) {
		due.WarmupPlanAt = e.planWarmupLocked(now)
		e.dirty = true
		return nil
	}
	return e.startWarmupLocked(due, false, now)
}

func (e *Engine) startWarmupLocked(acc *account, manual bool, now time.Time) *WarmupJob {
	w := e.cfg.Warmup
	prompt := WarmupPrompt(warmupPromptMin + int(e.randN(warmupPromptMax-warmupPromptMin+1)))
	job := &WarmupJob{AuthID: acc.ID, JobToken: cryptorand.Text(), Model: w.Model, ReasoningEffort: w.ReasoningEffort, Prompt: prompt, Manual: manual, PlanAt: acc.WarmupPlanAt, Period: acc.WarmupFor, claimedAt: now}

	e.dirty = true
	if e.pendingWarmup == nil {
		e.pendingWarmup = make(map[string]string)
	}
	e.pendingWarmup[acc.ID] = job.JobToken
	return job
}

// ReadyWarmup discards a claimed job if the window opened during preparation.
func (e *Engine) ReadyWarmup(job *WarmupJob, stopped bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.isWarmupPickLocked(job.AuthID, job.JobToken) {
		return false
	}
	now := e.now()
	acc := e.accounts[job.AuthID]
	if !stopped && acc != nil && !acc.Draining && !acc.lastChatPickAt.After(job.claimedAt) && e.cfg.Warmup.Model == job.Model &&
		(job.Manual || (e.cfg.Warmup.Enabled && !e.cfg.warmupBlockedByOrder() && !now.Before(e.access.RetryAt))) {
		if _, unopened := e.unopenedSince(acc, now); unopened && !acc.exhausted(now) {
			return true
		}
	}
	delete(e.pendingWarmup, job.AuthID)
	return false
}

// CheckBatchWarmup filters against the current engine state, including quota
// updates and assignments from live traffic.
func (e *Engine) CheckBatchWarmup(authID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.checkBatchWarmupLocked(e.accounts[authID], e.now())
}

func (e *Engine) checkBatchWarmupLocked(acc *account, now time.Time) error {
	if acc == nil {
		return ErrWarmupUnconfirmed
	}
	if e.pendingWarmup[acc.ID] != "" || acc.awaitingWarmup(now) {
		return ErrWarmupBusy
	}
	entry := rankEntry(e.cfg, acc, nil, now)
	if entry.Opened {
		return ErrWindowRunning
	}
	if entry.Exhausted {
		return ErrWarmupExhausted
	}
	if acc.Draining {
		return ErrDraining
	}
	if entry.WeeklyState == WeeklyUnknown {
		return ErrWarmupUnconfirmed
	}
	return nil
}

// StartVerifiedWarmup claims a manual job only if the fresh idle observation
// still holds after concurrent routing and quota updates.
func (e *Engine) StartVerifiedWarmup(authID string, observedAt time.Time) (*WarmupJob, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	acc := e.accounts[authID]
	if err := e.checkBatchWarmupLocked(acc, now); err != nil {
		return nil, err
	}
	if acc.lastChatPickAt.After(observedAt) {
		return nil, ErrWindowRunning
	}
	if observedAt.IsZero() || !acc.WeeklyIdleAt.Equal(observedAt) {
		return nil, ErrWarmupUnconfirmed
	}
	if acc.WarmupFor.IsZero() {
		acc.WarmupFor = observedAt
	}
	return e.startWarmupLocked(acc, true, now), nil
}

func (e *Engine) WarmupQuotaReady(authID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	acc := e.accounts[authID]
	now := e.now()
	return acc != nil && acc.Weekly.Active(now) && (acc.Short.Active(now) || acc.ShortStatus == ShortStateNone)
}

// FinishWarmup records the outcome of a sent request. errMsg is empty when CPA
// answered; status is the HTTP status. A failure is planned again for the next
// day; there is no other retry.
func (e *Engine) FinishWarmup(job *WarmupJob, status int, errMsg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	delete(e.pendingWarmup, job.AuthID)
	acc := e.ensureAccountLocked(job.AuthID)
	acc.WarmupLastAt = now
	ok := errMsg == "" && status >= 200 && status < 300
	if ok {
		acc.WarmupLastResult, acc.WarmupLastError = WarmupSent, ""
		if acc.Weekly.Active(now) {
			acc.WarmupLastResult = WarmupConfirmed
		}
		if acc.WarmupFor.Equal(job.Period) {
			acc.WarmupDoneFor = job.Period
		}
	} else {
		if errMsg == "" {
			errMsg = "HTTP " + itoa(status)
		}
		if len(errMsg) > 200 {
			errMsg = errMsg[:200]
		}
		acc.WarmupLastResult, acc.WarmupLastError = WarmupFailed, errMsg
		if acc.WarmupFor.Equal(job.Period) {
			acc.WarmupPlanAt = e.planWarmupLocked(now.Add(24 * time.Hour))
		}
	}
	if !job.Manual {
		acc.countWarmup(warmupDay(e.cfg.Warmup, now))
		e.warmup.Count++
		w := e.cfg.Warmup
		e.warmup.NextAt = now.Add(e.randBetween(w.SpacingMin, w.SpacingMax))
	}
	e.dirty = true
	result := WarmupSent
	if !ok {
		result = WarmupFailed
	}
	e.emitLocked(EventWarmup, WarmupEvent{At: logTime(now), AuthID: job.AuthID, Result: result, Manual: job.Manual, Model: job.Model, Effort: job.ReasoningEffort,
		Prompt: job.Prompt, HTTPStatus: status, Error: acc.WarmupLastError, PlanAt: logTime(job.PlanAt), Period: logTime(job.Period), TodayCount: e.warmup.Count,
		AccountToday: acc.warmupToday(warmupDay(e.cfg.Warmup, now))})
}

func (e *Engine) WarmupWanted() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.Warmup.Enabled && !e.cfg.warmupBlockedByOrder() && !e.now().Before(e.access.RetryAt)
}

// isWarmupPickLocked matches the private token of the request in flight for id.
func (e *Engine) isWarmupPickLocked(id, token string) bool {
	return token != "" && e.pendingWarmup[id] == token
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
