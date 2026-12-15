package reorder

import (
	"maps"
	"time"
)

// Five-minute buckets keep rolling counters bounded and independent of the
// log flush interval and the most recent 300 diagnostic decisions.
type Activity struct {
	Since    time.Time        `json:"since"`
	Picks    map[string]int64 `json:"picks,omitempty"`
	Rules    map[string]int64 `json:"rules,omitempty"`
	Moves    map[string]int64 `json:"moves,omitempty"`
	Failures map[string]int64 `json:"failures,omitempty"`
	Usage    int64            `json:"usage"`
}

const bucketWidth = 5 * time.Minute
const maxBuckets = 24 * time.Hour / bucketWidth

func (e *Engine) activityLocked(now time.Time) *Activity {
	e.dirty = true
	t := now.UTC().Truncate(bucketWidth)
	if n := len(e.metrics); n > 0 && t.Equal(e.metrics[n-1].Since) {
		return &e.metrics[n-1]
	}
	e.metrics = append(e.metrics, Activity{Since: t})
	if len(e.metrics) > int(maxBuckets) {
		e.metrics = e.metrics[1:]
	}
	return &e.metrics[len(e.metrics)-1]
}

func (e *Engine) summaryLocked(now time.Time) Activity {
	var result Activity
	for _, b := range e.metrics {
		if now.Sub(b.Since) >= 24*time.Hour || b.Since.After(now) {
			continue
		}
		if result.Since.IsZero() {
			result.Since = b.Since
		}
		result.Usage += b.Usage
		sumCounts(&result.Picks, b.Picks)
		sumCounts(&result.Rules, b.Rules)
		sumCounts(&result.Moves, b.Moves)
		sumCounts(&result.Failures, b.Failures)
	}
	return result
}

func sumCounts(dst *map[string]int64, src map[string]int64) {
	if *dst == nil {
		*dst = maps.Clone(src)
		return
	}
	for k, v := range src {
		(*dst)[k] += v
	}
}

func (e *Engine) copyActivityLocked() []Activity {
	buckets := append([]Activity(nil), e.metrics...)
	// Only the newest bucket can still be mutated after unlocking.
	if n := len(buckets); n > 0 {
		b := &buckets[n-1]
		b.Picks = maps.Clone(b.Picks)
		b.Rules = maps.Clone(b.Rules)
		b.Moves = maps.Clone(b.Moves)
		b.Failures = maps.Clone(b.Failures)
	}
	return buckets
}
