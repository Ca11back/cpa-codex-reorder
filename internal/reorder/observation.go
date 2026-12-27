package reorder

import "time"

func (a *account) pending(now time.Time) bool {
	return !a.ProvisionalOpenAt.IsZero() && a.ProvisionalOpenAt.Add(pendingTTL).After(now)
}

// For the first seconds of a new window a zero-percent quota response
// looks exactly like an idle placeholder. Keep the actual reset supplied by
// a usage callback. Older windows can still be cleared by a genuine reset.
func (w *Window) justStarted(at time.Time) bool {
	if !w.Active(at) {
		return false
	}
	start := w.ResetAt.Add(-time.Duration(w.WindowMinutes) * time.Minute)
	return !at.After(start.Add(probeIdleSkewAt)) && !at.Before(start.Add(-probeIdleSkewAt))
}

// A negative observation is data too. Keep its timestamp even after clearing
// the window so that a late response cannot bring an old window back.
func (e *Engine) observeWeekly(a *account, w *Window, idle bool, at, now time.Time) bool {
	if at.Before(a.WeeklyIdleAt) || (a.Weekly != nil && at.Before(a.Weekly.ObservedAt)) ||
		(idle && (a.Weekly.justStarted(at) || a.lastChatPickAt.After(at) || a.ProvisionalOpenAt.After(at))) {
		return false
	}
	if !idle && w == nil {
		return false
	}
	if a.Weekly != nil {
		reason := ""
		if idle {
			reason = "idle"
		} else if !sameWindow(w.ResetAt, a.Weekly.ResetAt) {
			reason = "replaced"
		}
		e.closeWeeklyLocked(a, now, reason)
	}
	a.Uncertain = false
	a.ProvisionalOpenAt = time.Time{}
	a.pendingCount = 0
	if idle {
		a.Weekly = nil
		a.WeeklyIdleAt = at
		return true
	}
	a.Weekly = copyWindow(w)
	a.Weekly.ObservedAt = at
	a.WeeklyIdleAt = time.Time{}
	if w.Active(now) {
		if a.WarmupLastResult == WarmupSent && now.Sub(a.WarmupLastAt) <= warmupVerifyAfter {
			a.WarmupLastResult = WarmupConfirmed
		}
		a.clearWarmupPlan()
	}
	return true
}

func (a *account) observeShort(w *Window, status string, at time.Time) bool {
	if (status == ShortStateIdle && a.Short.justStarted(at)) || at.Before(a.ShortIdleAt) || (a.Short != nil && at.Before(a.Short.ObservedAt)) {
		return false
	}
	a.ShortStatus = status
	if status != "" {
		a.Short = nil
		a.ShortIdleAt = at
	} else {
		a.Short = copyWindow(w)
		a.Short.ObservedAt = at
		a.ShortIdleAt = time.Time{}
	}
	return true
}

// SetDraining changes admission only; existing bindings continue to be served.
func (e *Engine) SetDraining(id string, drain bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.ensureAccountLocked(id)
	a.Draining = drain
	if drain {
		a.WarmupPlanAt = time.Time{}
	}
	e.dirty = true
}

// ids is always a private candidate slice, never the host's list.
func withoutDrained(ids []string, accounts map[string]*account) []string {
	out := ids[:0]
	for _, id := range ids {
		if a := accounts[id]; a == nil || !a.Draining {
			out = append(out, id)
		}
	}
	return out
}
