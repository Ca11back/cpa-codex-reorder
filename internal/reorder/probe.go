package reorder

import "time"

// EventProbe: the result of one quota query, written to CPA's log.
const EventProbe = "probe"

// ProbeEvent is the log form of a quota query result.
type ProbeEvent struct {
	At          time.Time  `json:"at"`
	AuthID      string     `json:"auth"`
	Error       string     `json:"error,omitempty"`
	WeeklyState string     `json:"weekly_state,omitempty"`
	WeeklyUsed  *float64   `json:"weekly_used_pct,omitempty"`
	WeeklyReset *time.Time `json:"weekly_reset,omitempty"`
	ShortUsed   *float64   `json:"short_used_pct,omitempty"`
	ShortReset  *time.Time `json:"short_reset,omitempty"`
	// ShortState is one of the Short* states (open, idle, none, unknown).
	ShortState string `json:"short_state,omitempty"`
	// Ignored lists windows dropped because a request reported newer data meanwhile.
	Ignored []string `json:"ignored,omitempty"`
}

// ApplyProbe records a quota query result for an account. observedAt is when the
// query was sent. Data observed later (from requests) is never overwritten, and
// a query that finds no running weekly window does not undo an assignment made
// after it was sent.
func (e *Engine) ApplyProbe(authID string, res ProbeResult, observedAt time.Time) AccountView {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	if observedAt.IsZero() || observedAt.After(now) {
		observedAt = now
	}
	acc := e.ensureAccountLocked(authID)
	if !observedAt.Before(acc.LastProbeAt) {
		acc.LastProbeAt = observedAt
		acc.LastProbeError = ""
	}
	ev := ProbeEvent{At: logTime(now), AuthID: authID}
	// Don't advance an idle timestamp past an in-flight usage callback.
	// It may carry an earlier observation time even if delivered after this probe.
	opening := e.pendingWarmup[authID] != "" || acc.awaitingWarmup(observedAt)
	if res.Weekly != nil || res.WeeklyIdle {
		if (opening && res.WeeklyIdle) || !e.observeWeekly(acc, res.Weekly, res.WeeklyIdle, observedAt, now) {
			ev.Ignored = append(ev.Ignored, "weekly")
		}
	}
	status := ""
	if res.ShortIdle {
		status = ShortStateIdle
	}
	if res.NoShort {
		status = ShortStateNone
	}
	if (res.Short != nil || status != "") && ((opening && res.ShortIdle) || !acc.observeShort(res.Short, status, observedAt)) {
		ev.Ignored = append(ev.Ignored, "short")
	}
	e.dirty = true

	loads := e.loadsLocked(now)
	entry := rankEntry(e.cfg, acc, loads, now)
	ev.WeeklyState = entry.WeeklyState
	if acc.Weekly.Active(now) {
		used, reset := acc.Weekly.UsedPercent, logTime(acc.Weekly.ResetAt)
		ev.WeeklyUsed, ev.WeeklyReset = &used, &reset
	}
	if acc.Short.Active(now) {
		used, reset := acc.Short.UsedPercent, logTime(acc.Short.ResetAt)
		ev.ShortUsed, ev.ShortReset = &used, &reset
	}
	ev.ShortState = shortState(acc, now)
	e.emitLocked(EventProbe, ev)
	return e.accountViewLocked(acc, entry, loads)
}

// 5h window states shown on the dashboard. The 5h window only matters for
// ranking when it is exhausted; these states are informational.
const (
	ShortStateOpen    = "open"
	ShortStateIdle    = "idle"    // the window exists but is not running (no use in the last 5h)
	ShortStateNone    = "none"    // the account has no 5h limit (weekly-only plan)
	ShortStateUnknown = "unknown" // nothing known yet
)

func shortState(acc *account, now time.Time) string {
	switch {
	case acc.Short.Active(now):
		return ShortStateOpen
	case acc.ShortStatus == ShortStateNone:
		return ShortStateNone
	case acc.ShortStatus == ShortStateIdle, acc.Short != nil:
		// A stored window whose reset has passed is not running either.
		return ShortStateIdle
	default:
		return ShortStateUnknown
	}
}

// RecordProbeError records a failed quota query; the stored quota is kept.
func (e *Engine) RecordProbeError(authID, message string) AccountView {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	acc := e.ensureAccountLocked(authID)
	acc.LastProbeAt = now
	acc.LastProbeError = message
	e.dirty = true
	e.emitLocked(EventProbe, ProbeEvent{At: logTime(now), AuthID: authID, Error: message})
	loads := e.loadsLocked(now)
	return e.accountViewLocked(acc, rankEntry(e.cfg, acc, loads, now), loads)
}

// ProbeInfo describes an account for the quota query planner.
type ProbeInfo struct {
	// DataAt is when the account's quota data was last updated (from a request
	// or a query), zero when there is none.
	DataAt         time.Time
	LastProbeAt    time.Time
	LastProbeError string
}

// ProbeInfo returns what the plugin knows about an account's quota freshness.
func (e *Engine) ProbeInfo(authID string) ProbeInfo {
	e.mu.Lock()
	defer e.mu.Unlock()
	acc := e.accounts[authID]
	if acc == nil {
		return ProbeInfo{}
	}
	info := ProbeInfo{DataAt: acc.WeeklyIdleAt, LastProbeAt: acc.LastProbeAt, LastProbeError: acc.LastProbeError}
	if acc.Weekly != nil && acc.Weekly.ObservedAt.After(info.DataAt) {
		info.DataAt = acc.Weekly.ObservedAt
	}
	// An opening has invalidated the preflight reading. Allow an explicit
	// refresh while waiting for confirmation, even inside the freshness window.
	if acc.needsWarmupEvidence() {
		info.DataAt = time.Time{}
	}
	return info
}
