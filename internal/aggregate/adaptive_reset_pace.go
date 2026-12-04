package aggregate

import (
	"math"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func resetSimulationDemand(state simulationState, name quota.WindowName) float64 {
	demand := state.totalDemand[name]
	if state.now.Before(state.paceUntil) {
		demand *= float64(state.pacePercent) / 100
	}
	return demand
}

// Apply the same expiry preference as routing while a credit needs the
// current allowance spent. With no such deadline, keep the pooled forecast.
func simulationSpendPriorities(state simulationState) []quota.WeeklyRouteTarget {
	if !state.adaptivePace {
		return nil
	}
	byAccount := make(map[string]quota.WeeklyRouteTarget)
	record := func(a simulationAccount, until time.Time, natural bool) {
		previous, found := byAccount[a.key]
		if until.IsZero() || found && (previous.Until.Before(until) || previous.Until.Equal(until) && !natural) {
			return
		}
		byAccount[a.key] = quota.WeeklyRouteTarget{Account: a.key, Until: until, ResetAt: a.windows[quota.Window7Day].resetAt, Natural: natural}
	}
	for _, credit := range state.credits {
		a := state.accounts[credit.accountKey]
		if simulationAccountAvailable(a) {
			record(a, weeklyCreditDeadline(state, a, credit), false)
		}
	}
	for _, a := range state.accounts {
		reset := a.windows[quota.Window7Day].resetAt
		if simulationAccountAvailable(a) && reset.After(state.now) && reset.Sub(state.now) <= quota.WeeklyQuotaSpendPriorityWindow {
			record(a, reset, true)
		}
	}
	if len(byAccount) == 0 {
		return nil
	}
	targets := make([]quota.WeeklyRouteTarget, 0, len(byAccount))
	for _, t := range byAccount {
		targets = append(targets, t)
	}
	slices.SortFunc(targets, func(a, b quota.WeeklyRouteTarget) int {
		if by := a.Until.Compare(b.Until); by != 0 {
			return by
		}
		if a.Natural != b.Natural {
			if a.Natural {
				return -1
			}
			return 1
		}
		if a.Account == b.Account {
			return 0
		}
		if smallerWeeklyDrain(state, state.accounts[a.Account], state.accounts[b.Account], a.Until) {
			return -1
		}
		return 1
	})
	return targets
}

// Forecast a later schedule-authorised reserve release only on a branch
// that commits to the corresponding next redemption.
func branchAdaptiveReserveSpend(node resetSearchNode, event simulationEvent) (resetSearchNode, bool) {
	state := node.state
	if event.kind != simulationEventExhaustion || state.nextAccountKey != "" {
		return node, false
	}
	account := state.accounts[event.accountKey]
	window := account.windows[event.window]
	if event.window != quota.Window7Day || window.reservePct <= 0 || window.reserveReleased || window.remaining != window.reservePct {
		return node, false
	}
	var next simulationCredit
	for _, credit := range state.credits {
		if credit.accountKey != account.key || !credit.supported || credit.fixedAt != nil ||
			credit.grantedAt.After(state.now) || credit.expiresAt == nil ||
			quota.KeepCreditForAnnouncedReset(state.now, state.globalResetAt, credit.expiresAt) ||
			quota.ResetCreditSpendDeadline(state.now, window.resetAt, *credit.expiresAt).IsZero() {
			continue
		}
		if next.expiresAt == nil || credit.expiresAt.Before(*next.expiresAt) ||
			(credit.expiresAt.Equal(*next.expiresAt) && credit.id < next.id) {
			next = credit
		}
	}
	if next.id == "" {
		return node, false
	}
	account = cloneSimulationAccount(account)
	window.reserveReleased = true
	account.windows[event.window] = window
	if !simulationAccountAvailable(account) {
		return node, false
	}
	branch := cloneResetSearchNode(node)
	branch.state.accounts[account.key] = account
	branch.state.nextAccountKey = account.key
	branch.state.reserveCredit = next.id
	return branch, true
}

// Settle all windows due to run out at this instant. Rounded event times
// can leave a fractional remainder, hiding a gap until another event at
// the same instant, when there is no time left to model a slowdown.
func finishAdaptiveExhaustions(previous, state simulationState) simulationState {
	allocation := allocateResetDemand(previous)
	cloned := false
	for key, account := range previous.accounts {
		if !simulationAccountAvailable(account) {
			continue
		}
		for name, before := range account.windows {
			if at, ok := simulationExhaustionAt(previous, before, allocation.burnRate(previous, account, name)); ok && at.Equal(state.now) {
				if !cloned {
					state = cloneSimulationState(state)
					cloned = true
				}
				current := state.accounts[key].windows[name]
				current.remaining = simulationReserveFloor(current)
				state.accounts[key].windows[name] = current
			}
		}
	}
	return state
}

func (node *resetSearchNode) recordStateAndPace(state simulationState) {
	node.state = state
	if node.nextPace == nil && state.now.Before(state.paceUntil) {
		node.nextPace = &quota.ResetPacePhase{From: state.now, Until: state.paceUntil, Percent: state.pacePercent}
	}
}

// Retry with the slowdown spread from the first redemption, or from now if
// a slowdown is already in progress. Keep the new plan only if it protects
// coverage and use of expiring credits.
func smoothAdaptiveResetPace(initial simulationState, baseline resetSearchNode, baselineExact, continuing bool) (resetSearchNode, bool) {
	phase := baseline.nextPace
	if phase == nil {
		return baseline, baselineExact
	}
	start := initial.now
	if !continuing {
		if len(baseline.consumptions) == 0 {
			return baseline, baselineExact
		}
		start = baseline.consumptions[0].useBy
	}
	if !start.Before(phase.From) {
		return baseline, baselineExact
	}
	span := phase.Until.Sub(start).Seconds()
	deferred := float64(100-phase.Percent) * phase.Until.Sub(phase.From).Seconds()
	percent := min(99, int(math.Floor(100-deferred/span+1e-9)))
	if continuing {
		initial.paceUntil = phase.Until
		initial.pacePercent = percent
	} else {
		initial.paceAfterFirst = &quota.ResetPacePhase{From: start, Until: phase.Until, Percent: percent}
	}
	candidate, exact, feasible := searchResetSchedule(initial)
	if !feasible || candidate.nextPace == nil || !candidate.nextPace.From.Equal(start) ||
		candidate.state.objective.GapDurationSeconds > baseline.state.objective.GapDurationSeconds ||
		expiringResetUses(initial, candidate) < expiringResetUses(initial, baseline) {
		return baseline, baselineExact
	}
	if !continuing && (len(candidate.consumptions) == 0 ||
		candidate.consumptions[0].creditRef() != baseline.consumptions[0].creditRef()) {
		return baseline, baselineExact
	}

	// Spreading the load can delay a redemption. If that redemption would
	// move the weekly refill that the original slowdown promised, its end
	// time no longer applies to the new route through the credits.
	for key, account := range initial.accounts {
		if weekly, ok := account.windows[quota.Window7Day]; ok &&
			weeklyRefillDue(initial, key, weekly, baseline.consumptions, phase.Until) &&
			!weeklyRefillDue(initial, key, weekly, candidate.consumptions, phase.Until) {
			return baseline, baselineExact
		}
	}

	// Both quantities are weighted quota percentages. Allow at most one
	// percentage point of pace rounding over the changed phase.
	var rounding float64
	for _, name := range sharedResetWindows() {
		rounding += initial.totalDemand[name] * span / 100
	}
	if candidate.state.objective.UnmetDemandPctSeconds > baseline.state.objective.UnmetDemandPctSeconds+rounding ||
		candidate.state.objective.WeightedDiscardedPct > baseline.state.objective.WeightedDiscardedPct+rounding {
		return baseline, baselineExact
	}
	return candidate, exact
}

func weeklyRefillDue(initial simulationState, accountKey string, window simulationWindow, uses []resetSearchConsumption, at time.Time) bool {
	if window.period <= 0 || window.resetAt.IsZero() {
		return false
	}
	next := window.resetAt
	var replacedAt time.Time
	if !initial.globalResetAt.IsZero() && !initial.globalResetAt.After(at) {
		if initial.globalResetAt.Equal(at) {
			return true
		}
		replacedAt = initial.globalResetAt
	}
	for _, use := range uses {
		if use.accountKey == accountKey && use.useBy.Before(at) && use.useBy.After(replacedAt) {
			replacedAt = use.useBy
		}
	}
	if !replacedAt.IsZero() {
		next = replacedAt.Add(window.period)
	}
	return !next.After(at) && at.Sub(next)%window.period == 0
}

func expiringResetUses(initial simulationState, node resetSearchNode) int {
	count := 0
	for _, use := range node.consumptions {
		if initial.credits[use.creditRef()].expiresAt != nil {
			count++
		}
	}
	return count
}

// bridgeAdaptiveReset stretches the last spendable tranche when exhaustion
// would leave the pool dry and no credit can be redeemed without waste.
func bridgeAdaptiveReset(node resetSearchNode, depleted simulationState) (resetSearchNode, bool) {
	start := node.state.now
	if !depleted.now.After(start) || start.Before(node.state.paceUntil) {
		return node, false
	}
	until := nextAdaptiveRefill(depleted)
	if !until.After(depleted.now) {
		return node, false
	}
	// The depletion event was the next event from start. Slowing its
	// proportional burn preserves that tranche until the refill. Any
	// intervening recovery can only add capacity to this estimate.
	fraction := float64(depleted.now.Sub(start)) / float64(until.Sub(start))
	// A known weekly load change can make elapsed time a poor proxy for
	// work. If a short window also binds, keep its constant-rate bound.
	if len(node.state.demandPhases) > 0 {
		through := weeklyDemandBetween(node.state, start, until)
		if through > 0 {
			weeklyFraction := weeklyDemandBetween(node.state, start, depleted.now) / through
			if node.state.totalDemand[quota.Window5Hour] > 0 {
				fraction = min(fraction, weeklyFraction)
			} else {
				fraction = weeklyFraction
			}
		}
	}
	percent := min(99, int(math.Floor(100*fraction+1e-9)))
	node.state.paceUntil = until
	node.state.pacePercent = percent
	if node.nextPace == nil {
		node.nextPace = &quota.ResetPacePhase{From: start, Until: until, Percent: percent}
	}
	return node, true
}

func nextAdaptiveRefill(depleted simulationState) time.Time {
	blocked := blockedResetDemandShare(depleted)
	depleted.totalDemand = nil
	depleted.demandPhases = nil
	depleted.paceUntil = time.Time{}
	depleted.paceAfterFirst = nil
	through := depleted.now.Add(quota.PeriodFor(quota.Window7Day) + quota.PeriodFor(quota.Window5Hour))
	if through.After(depleted.horizon) {
		depleted.horizon = through
	}
	for {
		event, ok := nextSimulationEvent(depleted)
		if !ok {
			return time.Time{}
		}
		depleted.now = event.at
		if event.kind == simulationEventConsumption {
			var skipped bool
			depleted, skipped = skipFullWeeklyScheduledReset(depleted, event)
			if skipped {
				continue
			}
			var applied bool
			depleted, _, applied = applySimulationCredit(depleted, event.accountKey, event.creditID)
			if !applied {
				return time.Time{}
			}
		} else {
			depleted = processSimulationEvent(depleted, event)
		}
		if blockedResetDemandShare(depleted) < blocked {
			return depleted.now
		}
	}
}
