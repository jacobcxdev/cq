package aggregate

import (
	"errors"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// DemandFactors are realised / forecast workload ratios, oldest first.
// ConfirmedGlobals contains provider-wide events known at decision time.
type ResetHistory struct {
	DemandFactors    []float64
	ConfirmedGlobals []time.Time
}

type ResetComparison struct {
	Baseline, Candidate, Hindsight ResetScheduleObjective
	Evaluated, Changed             bool
}

// CompareResetReplay freezes both decisions before inspecting realised
// demand. Hindsight is an informed comparator, not an optimality bound.
func CompareResetReplay(input ResetScheduleInput, demand []ResetDemandPhase, until time.Time, history ResetHistory) (ResetComparison, error) {
	var out ResetComparison
	if !until.After(input.Now) || !input.AdaptivePace || len(demand) == 0 || !demand[0].From.Equal(input.Now) {
		return out, errors.New("invalid replay origin or mode")
	}
	baseline := RecommendResetSchedule(input)
	candidate, evaluated := ShadowResetPlan(input, baseline, history)
	// Only realised demand can differ. Future balances, eligibility and
	// credits must never replace the initial portfolio.
	actual := input
	actual.DemandPhases = demand
	actual.DemandHint = nil
	for i, p := range demand {
		if !p.From.Before(until) || (i > 0 && !p.From.After(demand[i-1].From)) {
			return out, errors.New("invalid replay demand interval")
		}
	}
	realised, blocks := normaliseResetScheduleInput(actual)
	if len(blocks) > 0 || !baseline.Complete {
		return out, errors.New("incomplete replay inputs")
	}
	hindsight := RecommendResetSchedule(actual)
	if !hindsight.Complete {
		return out, errors.New("incomplete hindsight plan")
	}
	out.Evaluated = evaluated
	out.Changed = firstOrder(baseline) != firstOrder(candidate)
	for _, pair := range []struct {
		plan ResetSchedule
		dst  *ResetScheduleObjective
	}{{baseline, &out.Baseline}, {candidate, &out.Candidate}, {hindsight, &out.Hindsight}} {
		value, ok := replayResetOrder(realised, pair.plan, until, time.Time{})
		if !ok {
			return ResetComparison{}, errors.New("infeasible replay")
		}
		*pair.dst = value.ResetScheduleObjective
	}
	return out, nil
}

func firstOrder(plan ResetSchedule) ResetScheduleCreditRef {
	for _, item := range plan.Items {
		if !item.UseAt.IsZero() {
			return item.creditRef()
		}
	}
	return ResetScheduleCreditRef{}
}

type replayOutcome struct {
	ResetScheduleObjective
	retained, available float64
}

// Replay redemption order under identical offered demand. Do not assume
// users followed pace advice. Re-evaluate eligibility at actual depletion,
// never debit on a projected timestamp. Surprise supply is invisible until
// its event occurs, unlike an advance announcement.
func replayResetOrder(initial simulationState, plan ResetSchedule, until, surprise time.Time) (replayOutcome, bool) {
	state := cloneSimulationState(initial)
	state.horizon = until
	priority := make(map[ResetScheduleCreditRef]int)
	for i, item := range plan.Items {
		if !item.UseAt.IsZero() {
			priority[item.creditRef()] = len(plan.Items) - i
		}
	}
	for steps := 0; steps < 2048; steps++ {
		if !state.now.Before(until) {
			var retained, available float64
			for _, ref := range sortedCreditRefs(state.credits) {
				credit := state.credits[ref]
				if credit.availableAt(until) && credit.fixedAt == nil {
					retained += 100 * state.accounts[ref.AccountKey].multiplier
				}
			}
			for _, key := range sortedSimulationAccountKeys(state) {
				a := state.accounts[key]
				w := a.windows[quota.Window7Day]
				available += a.multiplier * max(0, w.remaining-simulationReserveFloor(w))
			}
			return replayOutcome{state.objective, retained, available}, true
		}
		event, found := nextSimulationEvent(state)
		if !surprise.IsZero() && !surprise.After(until) && (!found || !surprise.After(event.at)) {
			event = simulationEvent{at: surprise, kind: simulationEventGlobalReset}
			found = true
		}
		// Process coincident refills and expirations before selecting a credit.
		if (!found || event.at.After(state.now)) && simulationHasDemand(state) && blockedResetDemandShare(state) > 0 {
			choices := creditsForBlockedDemand(state, usefulResetCredits(state))
			if len(choices) > 0 {
				pick := choices[0]
				for _, c := range choices[1:] {
					if priority[ResetScheduleCreditRef{c.accountKey, c.id}] > priority[ResetScheduleCreditRef{pick.accountKey, pick.id}] {
						pick = c
					}
				}
				var ok bool
				state, _, ok = applySimulationCredit(state, pick.accountKey, pick.id)
				if !ok {
					return replayOutcome{}, false
				}
				continue
			}
		}
		if !found {
			state = advanceSimulationTo(state, until)
			continue
		}
		state = advanceSimulationTo(state, event.at)
		if event.kind == simulationEventGlobalReset && surprise.Equal(event.at) {
			surprise = time.Time{}
		}
		switch event.kind {
		case simulationEventConsumption:
			var skipped bool
			state, skipped = skipFullWeeklyScheduledReset(state, event)
			if !skipped {
				var ok bool
				state, _, ok = applySimulationCredit(state, event.accountKey, event.creditID)
				if !ok {
					return replayOutcome{}, false
				}
			}
		case simulationEventExpiryLead:
			state = processSimulationEvent(state, event)
			if simulationHasDemand(state) && resetCreditUseful(state, state.credits[event.creditRef()]) {
				var ok bool
				state, _, ok = applySimulationCredit(state, event.accountKey, event.creditID)
				if !ok {
					return replayOutcome{}, false
				}
			}
		case simulationEventExpiry:
			if state.accounts[event.accountKey].windows[quota.Window7Day].remaining == 0 && state.credits[event.creditRef()].supported {
				state.objective.UsefulExpiredUnused++
			}
			state = processSimulationEvent(state, event)
		default:
			state = processSimulationEvent(state, event)
		}
	}
	return replayOutcome{}, false
}
