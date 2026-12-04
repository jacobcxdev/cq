package aggregate

import (
	"math"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// Each correction applies only to the originating account's observed class.
// A nearby refill can end one account's forecast before the others.
func workloadDemandPhases(input ResetScheduleInput, state simulationState) []ResetDemandPhase {
	if len(input.DemandPhases) > 0 || input.DemandHint.Active(state.now) {
		return input.DemandPhases
	}
	type correction struct {
		until time.Time
		class int
		delta float64
	}
	var changes []correction
	classes := slices.Clone(state.workloads)
	rate := state.totalDemand[quota.Window7Day]
	for _, a := range input.Accounts {
		w := a.Windows[quota.Window7Day]
		f := w.WorkloadForecast
		if f == nil || !f.Until.After(state.now) || w.RateSource != ResetRateObserved || !finiteInRange(f.Rate, 0, math.MaxFloat64) {
			continue
		}
		delta := (f.Rate - w.BurnPctPerS) * float64(a.Multiplier)
		if delta == 0 {
			continue
		}
		class := -1
		if len(classes) > 0 {
			class = slices.IndexFunc(classes, func(c ResetWorkload) bool { return c.AccountKey == a.Key })
			if class < 0 || classes[class].BurnUnitsPerS != w.BurnPctPerS*float64(a.Multiplier) {
				continue
			}
			classes[class].BurnUnitsPerS = f.Rate * float64(a.Multiplier)
		}
		rate += delta
		changes = append(changes, correction{f.Until, class, delta})
	}
	if len(changes) == 0 {
		return nil
	}
	slices.SortFunc(changes, func(a, b correction) int { return a.until.Compare(b.until) })
	phase := func(at time.Time) ResetDemandPhase {
		p := ResetDemandPhase{From: at, Rate: max(0, rate)}
		if len(classes) > 0 {
			p.mix = &resetWorkloadMix{workloads: slices.Clone(classes), classifiedWeeklyDemand: p.Rate}
		}
		return p
	}
	phases := []ResetDemandPhase{phase(state.now)}
	for i, c := range changes {
		rate -= c.delta
		if c.class >= 0 {
			classes[c.class] = state.workloads[c.class]
		}
		if i == len(changes)-1 {
			// Restore the exact baseline when the last interval ends.
			rate = state.totalDemand[quota.Window7Day]
		} else if changes[i+1].until.Equal(c.until) {
			continue
		}
		phases = append(phases, phase(c.until))
	}
	return phases
}
