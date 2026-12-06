package aggregate

import (
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// applyBankedResetForecast follows the accepted schedule with the same refill
// and weighted demand model used by reset recommendations. It never searches
// for alternate credit timings or changes observed quota.
func applyBankedResetForecast(result *quota.AggregateResult, accounts []acctInfo, name quota.WindowName, period, now, announced int64) {
	if period <= 0 || (name != quota.Window5Hour && name != quota.Window7Day) {
		return
	}
	if !slices.ContainsFunc(accounts, func(a acctInfo) bool { return a.result.BankedResets != nil }) {
		return
	}
	state := simulationState{
		now: time.Unix(now, 0), horizon: time.Unix(now+period, 0),
		accounts: make(map[string]simulationAccount), credits: make(map[ResetScheduleCreditRef]simulationCredit),
		totalDemand: make(map[quota.WindowName]float64),
	}
	var firstReset int64
	var supply float64
	var haveBankedHistory, haveWeekly bool
	for i, a := range accounts {
		w, ok := a.result.Windows[name]
		if !ok {
			continue
		}
		current, ok := reportSimulationWindow(name, w, now)
		if !ok {
			return
		}
		key := strconv.Itoa(i)
		multiplier := float64(a.multiplier)
		windows := map[quota.WindowName]simulationWindow{name: current}
		other := quota.Window7Day
		if name == quota.Window7Day {
			other = quota.Window5Hour
		}
		if otherWindow, exists := a.result.Windows[other]; exists {
			gate, valid := reportSimulationWindow(other, otherWindow, now)
			if !valid {
				return
			}
			windows[other] = gate
			start, _ := a.result.BankedResets.WindowBounds(other, otherWindow, now)
			state.totalDemand[other] += multiplier * otherWindow.BurnRate(otherWindow.ResetAtUnix-start, now)
		}
		state.accounts[key] = simulationAccount{key: key, multiplier: multiplier, windows: windows}
		_, accountHasWeekly := windows[quota.Window7Day]
		haveWeekly = haveWeekly || accountHasWeekly
		start, _ := a.result.BankedResets.WindowBounds(name, w, now)
		haveBankedHistory = haveBankedHistory || start > w.ResetAtUnix-period
		state.totalDemand[name] += multiplier * w.BurnRate(w.ResetAtUnix-start, now)
		supply += multiplier * current.remaining
		if a.result.BankedResets == nil || !accountHasWeekly {
			continue
		}
		for _, at := range a.result.BankedResets.ScheduledAtUnix {
			if at <= now || at >= now+period {
				continue
			}
			when := time.Unix(at, 0)
			id := key + ":" + strconv.FormatInt(at, 10)
			state.credits[ResetScheduleCreditRef{key, id}] = simulationCredit{id: id, accountKey: key, supported: true, fixedAt: &when, forecastOnly: true}
			if firstReset == 0 || at < firstReset {
				firstReset = at
			}
		}
	}
	if haveWeekly && announced > now && announced <= now+period {
		state.globalResetAt = time.Unix(announced, 0)
	} else {
		announced = 0
	}
	paceRefill := func(scheduled int64) int64 {
		if name == quota.Window7Day && announced > 0 && (scheduled == 0 || announced < scheduled) {
			return announced
		}
		return scheduled
	}
	if len(state.credits) == 0 && !haveBankedHistory && announced == 0 {
		return
	}

	nextRefill := paceRefill(firstReset)
	projected := simulateBankedResetForecast(state, name, nextRefill)
	if projected.scheduledResetCount == 0 && !haveBankedHistory && announced == 0 {
		return
	}
	if projected.firstScheduledReset != firstReset {
		firstReset = projected.firstScheduledReset
		if next := paceRefill(firstReset); next != nextRefill {
			nextRefill = next
			projected = simulateBankedResetForecast(state, name, nextRefill)
		}
	}
	result.ScheduledResetCount, result.NextScheduledResetAtUnix = projected.scheduledResetCount, firstReset
	result.NextRefillAtUnix = nextRefill
	if name == quota.Window7Day {
		result.AnnouncedResetAtUnix = announced
	}
	result.GapStartS, result.GapDurationS, result.Burndown = 0, 0, 0
	result.WastedPct, result.WasteDeadlineS = 0, 0
	result.GaugePos, result.GaugeRatio, result.GaugeOverride = bankedForecastGauge(state, name, supply, projected)
	result.GapStartS, result.GapDurationS = projected.gapSeconds(state.now)
	result.Burndown = result.GapStartS
	if projected.replacedWeight > 0 && !projected.wasteAt.IsZero() {
		result.WastedPct = int(math.Round(projected.discarded / projected.replacedWeight))
		result.WasteDeadlineS = projected.wasteAt.Unix() - now
	}
	if projected.nextResetWeight > 0 {
		remaining := int(math.Round(projected.nextResetRemaining / projected.nextResetWeight))
		result.RemainingAtNextResetPct = &remaining
		result.NextRefillWastePct, result.NextRefillWasteAtUnix = &remaining, nextRefill
		result.PaceAdvice, result.PaceTargetPct = bankedResetPaceAdvice(state, name, nextRefill, supply, projected)
	}
	if name == quota.Window7Day && announced > 0 {
		phase := state
		phase.horizon = state.globalResetAt
		beforeReset := simulateBankedResetForecast(phase, name, announced)
		if beforeReset.nextResetWeight > 0 {
			start, duration := beforeReset.gapSeconds(state.now)
			pos, ratio, override := bankedForecastGauge(phase, name, supply, beforeReset)
			advice, target := result.PaceAdvice, result.PaceTargetPct
			if nextRefill != announced {
				advice, target = bankedResetPaceAdvice(phase, name, announced, supply, beforeReset)
			}
			result.AnnouncedResetForecast = &quota.AnnouncedResetForecast{
				GapStartS: start, GapDurationS: duration, GaugePos: pos, GaugeRatio: ratio, GaugeOverride: override,
				RemainingAtResetPct: int(math.Round(beforeReset.nextResetRemaining / beforeReset.nextResetWeight)),
				PaceAdvice:          advice, PaceTargetPct: target,
			}
		}
	}
	if name == quota.Window5Hour && announced != 0 && projected.gapStart.Equal(state.now) && projected.gapEnd.Unix() == announced {
		result.NextRefillAtUnix = announced
		result.RemainingAtNextResetPct = nil
		result.PaceAdvice, result.PaceTargetPct = quota.PaceNeedsRefill, nil
	}
}

func bankedForecastGauge(state simulationState, name quota.WindowName, supply float64, p bankedResetProjection) (pos int, ratio float64, override string) {
	pos = -1
	if demand, forecastSupply := state.totalDemand[name], supply+p.refillSupply; demand > 0 && forecastSupply > 0 {
		ratio = demand * state.horizon.Sub(state.now).Seconds() / forecastSupply
		pos = posFromRho(ratio)
	}
	if p.gapStart.IsZero() {
		if pos >= 0 {
			pos = max(3, pos)
		}
		return pos, ratio, ""
	}
	start, _ := p.gapSeconds(state.now)
	if float64(start) < imminentThresholdFor(name) {
		override = "imminent_block"
	}
	return max(0, min(2, pos)), ratio, override
}

type bankedResetProjection struct {
	gapStart, gapEnd, wasteAt           time.Time
	discarded, replacedWeight           float64
	refillSupply                        float64
	nextResetRemaining, nextResetWeight float64
	discardedThroughNext                float64
	refillCapacityBeforeNext            float64
	firstScheduledReset                 int64
	scheduledResetCount                 int
}

func (p bankedResetProjection) gapSeconds(now time.Time) (start, duration int64) {
	if p.gapStart.IsZero() {
		return 0, 0
	}
	return int64(math.Round(p.gapStart.Sub(now).Seconds())), max(1, int64(math.Round(p.gapEnd.Sub(p.gapStart).Seconds())))
}

func simulateBankedResetForecast(state simulationState, name quota.WindowName, nextRefill int64) bankedResetProjection {
	var p bankedResetProjection
	for {
		event, hasEvent := nextSimulationEvent(state)
		until := state.horizon
		if hasEvent {
			until = event.at
		}
		if until.After(state.now) && p.gapEnd.IsZero() {
			if simulationActiveMultiplier(state) == 0 {
				if p.gapStart.IsZero() {
					p.gapStart = state.now
				}
			} else if !p.gapStart.IsZero() {
				p.gapEnd = state.now
			}
		}
		state = advanceSimulationTo(state, until)
		if !hasEvent {
			break
		}
		if event.kind == simulationEventConsumption {
			var skipped bool
			state, skipped = skipFullWeeklyScheduledReset(state, event)
			if skipped {
				continue
			}
			if p.scheduledResetCount == 0 {
				p.firstScheduledReset = until.Unix()
			}
			p.scheduledResetCount++
		}
		switch {
		case event.kind == simulationEventGlobalReset && event.window == name:
			for _, key := range sortedSimulationAccountKeys(state) {
				p.recordRefill(state.accounts[key], name, event.kind, until, state.horizon, nextRefill)
			}
		case event.kind == simulationEventConsumption || (event.kind == simulationEventNaturalReset && event.window == name):
			p.recordRefill(state.accounts[event.accountKey], name, event.kind, until, state.horizon, nextRefill)
		}
		if event.kind == simulationEventConsumption {
			state, _, _ = applySimulationCredit(state, event.accountKey, event.creditID)
		} else {
			state = processSimulationEvent(state, event)
		}
	}
	if !p.gapStart.IsZero() && p.gapEnd.IsZero() {
		p.gapEnd = state.horizon
	}
	return p
}

func (p *bankedResetProjection) recordRefill(account simulationAccount, name quota.WindowName, kind simulationEventKind, at, horizon time.Time, nextRefill int64) {
	window, ok := account.windows[name]
	if !ok {
		return
	}
	left := window.remaining
	if at.Before(horizon) {
		p.refillSupply += account.multiplier * (100 - left)
	}
	weighted := left * account.multiplier
	p.discarded += weighted
	p.replacedWeight += account.multiplier
	if at.Unix() <= nextRefill {
		p.discardedThroughNext += weighted
	}
	if at.Unix() < nextRefill {
		p.refillCapacityBeforeNext += 100 * account.multiplier
	}
	if kind != simulationEventNaturalReset && at.Unix() == nextRefill {
		p.nextResetRemaining += weighted
		p.nextResetWeight += account.multiplier
	}
	if left > 0.01 && p.wasteAt.IsZero() {
		p.wasteAt = at
	}
}

func bankedResetPaceAdvice(state simulationState, name quota.WindowName, nextReset int64, observedSupply float64, current bankedResetProjection) (quota.PaceAdvice, *int) {
	cutoff := time.Unix(nextReset, 0)
	phase := state
	phase.horizon = cutoff
	projectAt := func(pct int) bankedResetProjection {
		demand := make(map[quota.WindowName]float64, len(state.totalDemand))
		for window, rate := range state.totalDemand {
			demand[window] = rate * float64(pct) / 100
		}
		phase.totalDemand = demand
		return simulateBankedResetForecast(phase, name, nextReset)
	}
	// Search in whole percentages so the displayed pace itself clears the
	// gap test. Only the interval before the next refill constrains this pace.
	maxSafe := func(safe, unsafe int) int {
		for unsafe-safe > 1 {
			mid := (safe + unsafe) / 2
			if projectAt(mid).gapStart.IsZero() {
				safe = mid
			} else {
				unsafe = mid
			}
		}
		return safe
	}
	if !current.gapStart.IsZero() && current.gapStart.Before(cutoff) {
		if current.gapStart.Equal(state.now) {
			return quota.PaceNeedsRefill, nil
		}
		safe := maxSafe(0, 100)
		return quota.PaceSlowDown, &safe
	}
	demand := state.totalDemand[name]
	if demand <= 0 {
		return "", nil
	}
	if current.nextResetRemaining >= current.nextResetWeight {
		// Current quota and intervening refills bound the work before cutoff.
		gross := observedSupply + current.refillCapacityBeforeNext
		bound := 100 * gross / (demand * cutoff.Sub(state.now).Seconds())
		if bound >= 101 && bound < float64(math.MaxInt)/2 {
			faster := maxSafe(100, int(bound)+1)
			probe := projectAt(faster)
			if faster > 100 && probe.gapStart.IsZero() && probe.nextResetRemaining < current.nextResetRemaining &&
				probe.discardedThroughNext < current.discardedThroughNext {
				return quota.PaceBurnHarder, &faster
			}
		}
	}
	return quota.PaceKeep, nil
}

func reportSimulationWindow(name quota.WindowName, w quota.Window, now int64) (simulationWindow, bool) {
	remaining := w.RemainingPercent()
	if w.ResetAtUnix <= now || remaining < 0 || remaining > 100 {
		return simulationWindow{}, false
	}
	return simulationWindow{remaining: remaining, resetAt: time.Unix(w.ResetAtUnix, 0), period: quota.PeriodFor(name)}, true
}
