package quota

import (
	"math"
	"time"
)

// DriftAt compares independent observations to the trajectory that was visible before
// replanning. A changed membership or epoch makes the old comparison invalid.
func (previous *WeeklyPlan) DriftAt(now, announced time.Time, accounts []ResetScheduleAccountInput) *int {
	if previous == nil || !now.After(previous.AsOf) || now.After(previous.Until) || len(accounts) != len(previous.Accounts) ||
		!announced.Equal(previous.GlobalResetAt) {
		return nil
	}
	var weighted, weight float64
	for _, a := range accounts {
		w, ok := a.Windows[Window7Day]
		if !ok || a.Multiplier <= 0 || !w.ResetAt.After(now) || !w.ResetAt.Equal(previous.ResetAt[a.Key]) {
			return nil
		}
		points := previous.Expected[a.Key]
		var expected float64
		found := false
		for i, p := range points {
			if p.At.Equal(now) {
				expected = p.Remaining
				found = true
				break
			}
			if p.At.After(now) {
				if i > 0 {
					before := points[i-1]
					fraction := float64(now.Sub(before.At)) / float64(p.At.Sub(before.At))
					expected = before.Remaining + fraction*(p.Remaining-before.Remaining)
					found = true
				}
				break
			}
		}
		if !found {
			return nil
		}
		weighted += (w.RemainingPct - expected) * float64(a.Multiplier)
		weight += float64(a.Multiplier)
	}
	if weight == 0 {
		return nil
	}
	delta := int(math.Round(weighted / weight))
	return &delta
}
