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

// ZAIFiveHourWeeklyPoints is the weekly allowance consumed by one full
// Coding Plan five-hour window. Independent of observed demand.
const ZAIFiveHourWeeklyPoints = 20.0

// ZAISpendDeadline retains a valid weekly deadline across short rollovers.
// An elapsed short clock says nothing about the new balance. A confirmed
// active block still wins. Count only refills strictly before weekly expiry.
func ZAISpendDeadline(result Result, now time.Time) time.Time {
	weekly := NaturalSpendDeadline(result, now, Window7Day)
	short, ok := result.Windows[Window5Hour]
	if weekly.IsZero() || !ok || short.ResetAtUnix > 0 && short.ResetAtUnix <= now.Unix() {
		return weekly
	}
	if short.RemainingPercent() == 0 {
		return time.Time{}
	}
	next := time.Unix(short.ResetAtUnix, 0)
	if !next.After(now) || !next.Before(weekly) {
		return weekly
	}
	cycles := 1 + (weekly.Sub(next)-1)/PeriodFor(Window5Hour)
	if result.Windows[Window7Day].RemainingPercent() > float64(cycles)*ZAIFiveHourWeeklyPoints {
		return next
	}
	return weekly
}
