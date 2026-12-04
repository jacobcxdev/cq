package aggregate

import (
	"iter"
	"math"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// ResetDemandPhase replaces total weekly demand (weighted points/second)
// starting at From. Equal boundaries are ambiguous and rejected.
type ResetDemandPhase struct {
	From time.Time
	Rate float64
	mix  *resetWorkloadMix
}

func activateDemandPhases(state *simulationState) {
	for len(state.demandPhases) > 0 && !state.demandPhases[0].From.After(state.now) {
		phase := state.demandPhases[0]
		state.totalDemand[quota.Window7Day] = phase.Rate
		if phase.mix != nil {
			state.resetWorkloadMix = *phase.mix
		}
		state.demandPhases = state.demandPhases[1:]
	}
}

func setResetDemandPhases(state *simulationState, phases []ResetDemandPhase, hint *quota.DemandHint) bool {
	phases = slices.Clone(phases)
	slices.SortFunc(phases, func(a, b ResetDemandPhase) int { return a.From.Compare(b.From) })
	for i, phase := range phases {
		if phase.From.IsZero() || !finiteInRange(phase.Rate, 0, math.MaxFloat64) || (i > 0 && phases[i-1].From.Equal(phase.From)) {
			return false
		}
	}
	state.demandPhases = phases
	activateDemandPhases(state)
	if hint == nil || !hint.Until.After(state.now) {
		return true
	}
	if !hint.Valid() {
		return false
	}
	from := hint.Start
	if from.Before(state.now) {
		from = state.now
	}
	// Explicit ordinary phases resume at/after expiry. With no measured
	// ordinary rate, use the unhinted forecast and mark the uncertainty.
	after := state.totalDemand[quota.Window7Day]
	if hint.OrdinaryKnown {
		after = hint.OrdinaryRate
	} else {
		state.confidence = ResetConfidenceLow
	}
	var held []ResetDemandPhase
	for _, phase := range state.demandPhases {
		if phase.From.Before(from) {
			held = append(held, phase)
		}
		if !phase.From.After(hint.Until) && (!hint.OrdinaryKnown || phase.From.Equal(hint.Until)) {
			after = phase.Rate
		}
	}
	begin, end := ResetDemandPhase{From: from, Rate: hint.ReferenceRate * hint.Multiplier}, ResetDemandPhase{From: hint.Until, Rate: after}
	if len(hint.Workloads) > 0 {
		classes := make([]ResetWorkload, 0, len(hint.Workloads))
		for _, c := range hint.Workloads {
			classes = append(classes, ResetWorkload{AccountKey: c.AccountKey, EligibleAccounts: c.EligibleAccounts, BurnUnitsPerS: c.BurnUnitsPerS})
		}
		frozen, ok := normaliseResetWorkloads(state.accounts, classes)
		if !ok {
			return false
		}
		ordinary := state.resetWorkloadMix
		begin.mix, end.mix = &frozen, &ordinary
	}
	held = append(held, begin, end)
	for _, phase := range state.demandPhases {
		if phase.From.After(hint.Until) {
			held = append(held, phase)
		}
	}
	state.demandPhases = held
	activateDemandPhases(state)
	return true
}

// weeklyDemandBetween returns weighted weekly points expected within a future
// interval, preserving all scheduled changes in workload and user hints.
func weeklyDemandBetween(state simulationState, from, until time.Time) float64 {
	var units float64
	for _, weightedPoints := range weeklyDemandIntervals(state, from, until) {
		units += weightedPoints
	}
	return units
}

// Boundaries can change both the rate and the eligible work. Use the same
// intervals to project depletion and to evaluate competing credit deadlines.
func weeklyDemandIntervals(state simulationState, from, until time.Time) iter.Seq2[resetWorkloadMix, float64] {
	return func(yield func(resetWorkloadMix, float64) bool) {
		cursor := from
		if cursor.Before(state.now) {
			cursor = state.now
		}
		if !until.After(cursor) {
			return
		}
		rate, mix := state.totalDemand[quota.Window7Day], state.resetWorkloadMix
		for _, phase := range state.demandPhases {
			if !phase.From.Before(until) {
				break
			}
			if phase.From.After(cursor) {
				if !yield(mix, rate*phase.From.Sub(cursor).Seconds()) {
					return
				}
				cursor = phase.From
			}
			rate = phase.Rate
			if phase.mix != nil {
				mix = *phase.mix
			}
		}
		yield(mix, rate*until.Sub(cursor).Seconds())
	}
}
