package quota

import (
	"math"
	"time"
)

// NaturalSpendDeadline returns the first applicable allowance's next refill.
// Callers supply comparable windows in priority order, excluding unrelated
// buckets. A known depleted window blocks spending even if weekly quota remains.
func NaturalSpendDeadline(result Result, now time.Time, windows ...WindowName) time.Time {
	if !result.IsUsable() {
		return time.Time{}
	}
	var deadline time.Time
	var primary Window
	for _, name := range windows {
		window, ok := result.Windows[name]
		if !ok {
			continue
		}
		pct := window.RemainingPercent()
		if !(pct > 0) || pct > 100 || window.ResetAtUnix <= now.Unix() {
			return time.Time{}
		}
		if deadline.IsZero() {
			deadline = time.Unix(window.ResetAtUnix, 0)
			primary = window
		} else if primary.RecentBurnRate != nil && window.RecentBurnRate != nil && BaseWindow(name) == Window5Hour {
			deadline = ConstrainedSpendDeadline(deadline, primary.RemainingPercent(), *primary.RecentBurnRate, time.Unix(window.ResetAtUnix, 0), PeriodFor(name), *window.RecentBurnRate)
		}
	}
	return deadline
}

// ConstrainedSpendDeadline advances a longer allowance's deadline when later
// short cycles cannot carry the remaining work. Rates are independently
// measured percentage points per second, never interchangeable percentages.
func ConstrainedSpendDeadline(deadline time.Time, remaining, rate float64, refill time.Time, period time.Duration, shortRate float64) time.Time {
	if !refill.Before(deadline) || refill.IsZero() || period <= 0 || !(rate > 0 && shortRate > 0) || math.IsInf(rate, 0) || math.IsInf(shortRate, 0) {
		return deadline
	}
	span := deadline.Sub(refill)
	perCycle := min(period.Seconds(), 100/shortRate)
	seconds := float64(span/period)*perCycle + min((span%period).Seconds(), perCycle)
	// Slow demand alone does not make the short refill urgent.
	if seconds < span.Seconds() && remaining > rate*seconds+1e-9 {
		return refill
	}
	return deadline
}
