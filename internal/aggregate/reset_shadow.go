package aggregate

import (
	"math"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// A preference breaks ties only among eligible remedies for blocked work.
// The live planner never supplies one. Pins, reserve and expiry events are
// processed by the normal search independently.
func preferredChoices(state simulationState, choices []simulationCredit) []simulationCredit {
	choices = creditsForBlockedDemand(state, choices)
	for i, c := range choices {
		if state.shadowPreference != "" && c.accountKey == state.shadowPreference {
			return choices[i : i+1]
		}
	}
	return choices
}

type resetScenario struct {
	state    simulationState
	surprise time.Time
	weight   float64
}

// Stratify recent observed errors into three equally populated groups.
// Use actual observations (including idle intervals), not assumed multipliers.
func resetScenarios(initial simulationState, input ResetScheduleInput, h ResetHistory) []resetScenario {
	factors := h.DemandFactors
	if len(factors) < 6 {
		return nil
	}
	factors = slices.Clone(factors[max(0, len(factors)-288):])
	for _, f := range factors {
		if !finiteInRange(f, 0, math.MaxFloat64) {
			return nil
		}
	}
	slices.Sort(factors)
	p := 0.0
	if initial.globalResetAt.IsZero() {
		if chance, ok := ForecastGlobalReset(h.ConfirmedGlobals, initial.now, 24*time.Hour); ok {
			p = chance
		}
	}
	var result []resetScenario
	for i := range 3 {
		bucket := factors[i*len(factors)/3 : (i+1)*len(factors)/3]
		factor := bucket[len(bucket)/2]
		state := cloneSimulationState(initial)
		state.demandPhases = slices.Clone(initial.demandPhases)
		scale := func(at time.Time) float64 {
			if hint := input.DemandHint; hint != nil && !at.Before(hint.Start) && at.Before(hint.Until) {
				return 1
			}
			return factor
		}
		for name, rate := range state.totalDemand {
			state.totalDemand[name] = rate * scale(initial.now)
			if math.IsInf(state.totalDemand[name], 0) {
				return nil
			}
		}
		for j := range state.demandPhases {
			phase := &state.demandPhases[j]
			phase.Rate *= scale(phase.From)
			if math.IsInf(phase.Rate, 0) {
				return nil
			}
		}
		weight := float64(len(bucket)) / float64(len(factors))
		result = append(result, resetScenario{state, time.Time{}, weight * (1 - p)})
		if p > 0 {
			// Midpoint approximation for a single unannounced event within a day.
			result = append(result, resetScenario{state, state.now.Add(12 * time.Hour), weight * p})
		}
	}
	return result
}

type resetRisk struct {
	unmet, gap, worstGap, expired, discarded, retained float64
	paths                                              []replayOutcome
}

func scoreOrder(plan ResetSchedule, scenarios []resetScenario) (resetRisk, bool) {
	var r resetRisk
	for _, s := range scenarios {
		for _, horizon := range []time.Duration{24 * time.Hour, 72 * time.Hour, quota.PeriodFor(quota.Window7Day)} {
			until := s.state.now.Add(horizon)
			o, ok := replayResetOrder(s.state, plan, until, s.surprise)
			if !ok {
				return resetRisk{}, false
			}
			r.paths = append(r.paths, o)
			if horizon < quota.PeriodFor(quota.Window7Day) {
				continue
			}
			r.unmet += s.weight * o.UnmetDemandPctSeconds
			r.gap += s.weight * float64(o.GapDurationSeconds)
			r.worstGap = max(r.worstGap, float64(o.GapDurationSeconds))
			r.expired += s.weight * float64(o.UsefulExpiredUnused)
			r.discarded += s.weight * o.WeightedDiscardedPct
			r.retained += s.weight * o.retained
		}
	}
	return r, true
}

// Worst-case totals can conceal a regression on a different path. Compare
// paired prefixes too, including the ordinary forecast with no surprise.
func (r resetRisk) preserves(base resetRisk) bool {
	for i, o := range r.paths {
		b := base.paths[i]
		// A quiet interval can hide displaced refills. For equally served work
		// protect headroom for a later burst, including unexpired credits.
		if o.retained < b.retained && math.Abs(o.UnmetDemandPctSeconds-b.UnmetDemandPctSeconds) < 1e-6 && o.available+o.retained+1e-6 < b.available+b.retained {
			return false
		}
		if o.UnmetDemandPctSeconds > b.UnmetDemandPctSeconds+1e-6 || o.GapDurationSeconds > b.GapDurationSeconds || o.UsefulExpiredUnused > b.UsefulExpiredUnused {
			return false
		}
	}
	return true
}

func (r resetRisk) better(b resetRisk) bool {
	for _, pair := range [][2]float64{{r.unmet, b.unmet}, {r.gap, b.gap}, {r.worstGap, b.worstGap}, {r.expired, b.expired}, {r.discarded, b.discarded}, {b.retained, r.retained}} {
		if math.Abs(pair[0]-pair[1]) > 1e-6 {
			return pair[0] < pair[1]
		}
	}
	return false
}

// ShadowResetPlan cannot publish actions. Compare the unchanged planner
// with alternative redemption priorities on the same demand and supply paths.
func ShadowResetPlan(input ResetScheduleInput, baseline ResetSchedule, history ResetHistory) (ResetSchedule, bool) {
	if !input.AdaptivePace || !baseline.Complete || !baseline.GeneratedAt.Equal(input.Now) || len(input.Accounts) > 8 || len(baseline.Items) < 2 || len(baseline.Items) > 8 {
		return baseline, false
	}
	state, blocks := normaliseResetScheduleInput(input)
	if len(blocks) > 0 {
		return baseline, false
	}
	scenarios := resetScenarios(state, input, history)
	if len(scenarios) == 0 {
		return baseline, false
	}
	scenarios = append(scenarios, resetScenario{state: state})
	best := baseline
	base, ok := scoreOrder(baseline, scenarios)
	if !ok {
		return baseline, false
	}
	score := base
	for _, key := range sortedSimulationAccountKeys(state) {
		if !slices.ContainsFunc(baseline.Items, func(i ResetScheduleItem) bool { return i.AccountKey == key }) {
			continue
		}
		alt := recommendWithPreference(input, key)
		if !alt.Complete {
			continue
		}
		risk, ok := scoreOrder(alt, scenarios)
		if ok && risk.preserves(base) && risk.better(score) {
			best, score = alt, risk
		}
	}
	return best, true
}
