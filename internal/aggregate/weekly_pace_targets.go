package aggregate

import (
	"math"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func hasMeasuredWeeklyRate(input ResetScheduleInput) bool {
	for _, a := range input.Accounts {
		w := a.Windows[quota.Window7Day]
		if w.RateSource != ResetRateObserved && !(w.RateSource == ResetRateEWMA && w.Samples >= 2) {
			return false
		}
	}
	return true
}

// Compare each phase to the same pre-forecast demand. This includes the
// simulator's cycle averages, which are valid for pace estimates but must
// not be published as measurements or used to verify credit feasibility.
func reportWeeklyRateTargets(plan *quota.WeeklyPlan, input ResetScheduleInput, state simulationState, scale int, minimum bool) {
	known := hasMeasuredWeeklyRate(input)
	if !known {
		plan.ObservedRate = 0
		plan.SustainedGapAt = time.Time{}
	}
	baseline := state.observedWeeklyDemand
	plan.PaceTargets = weeklyRateTargets(state, state.now, plan.Until, scale, minimum)
	if len(plan.PaceTargets) == 0 {
		return
	}
	first := plan.PaceTargets[0]
	plan.RateKnown = known
	plan.TargetPct = first.Percent
	switch {
	case !known && first.Percent == nil:
		plan.Advice = ""
	case first.Percent != nil && *first.Percent == 100:
		plan.Advice = quota.PaceKeep
	case first.Rate > baseline:
		plan.Advice = quota.PaceBurnHarder
	case first.Rate < baseline:
		plan.Advice = quota.PaceSlowDown
	default:
		plan.Advice = quota.PaceKeep
	}
}

func weeklyRateTargets(state simulationState, from, end time.Time, scale int, minimum bool) []quota.WeeklyPaceTarget {
	var targets []quota.WeeklyPaceTarget
	rate := state.totalDemand[quota.Window7Day]
	add := func(until time.Time) {
		if !until.After(from) {
			return
		}
		target := quota.WeeklyPaceTarget{From: from, Until: until, Rate: rate * (float64(scale) / 100)}
		if baseline := state.observedWeeklyDemand; baseline > 0 {
			ratio := (target.Rate / baseline) * 100
			if ratio >= 0 && ratio < float64(math.MaxInt) {
				// Round sustainable targets down and strictly required rates up.
				pct := int(math.Floor(ratio + 1e-9))
				if minimum {
					pct = int(math.Ceil(ratio - 1e-9))
				}
				target.Percent = &pct
			}
		}
		if n := len(targets); n > 0 && targets[n-1].Rate == target.Rate {
			targets[n-1].Until = until
		} else {
			targets = append(targets, target)
		}
		from = until
	}
	for _, phase := range state.demandPhases {
		if !phase.From.Before(end) {
			break
		}
		add(phase.From)
		rate = phase.Rate
	}
	add(end)
	return targets
}
