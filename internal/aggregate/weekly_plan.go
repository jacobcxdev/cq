package aggregate

import (
	"math"
	"time"

	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
)

// freeWeeklyProjection ends immediately before the named refill replaces quota.
type freeWeeklyProjection struct {
	gapAt       time.Time
	gapDuration time.Duration
	remaining   float64
	expected    map[string][]quota.WeeklyBalancePoint
	refillWaste *quota.WeeklyRefillWaste
}

func projectFreeWeekly(initial simulationState, until time.Time, percent int, trajectory bool) freeWeeklyProjection {
	return projectFreeWeeklyAtRefill(initial, until, percent, trajectory, time.Time{})
}

func projectFreeWeeklyAtRefill(initial simulationState, until time.Time, percent int, trajectory bool, refillAt time.Time) freeWeeklyProjection {
	s := cloneSimulationState(initial)
	// A flexible credit still determines which account receives work. Keeping
	// its deadline in the free branch does not schedule a redemption.
	for ref, credit := range s.credits {
		if credit.fixedAt != nil {
			delete(s.credits, ref)
		}
	}
	s.horizon = until
	s.paceUntil, s.pacePercent, s.paceAfterFirst = until, percent, nil
	p := freeWeeklyProjection{}
	// Bound optional drift evidence independently of the decision. Each account
	// needs at least a start and an end point for interpolation.
	const maxTrajectoryPoints = 4096
	if trajectory && len(s.accounts) <= maxTrajectoryPoints/2 {
		p.expected = make(map[string][]quota.WeeklyBalancePoint, len(s.accounts))
	}
	pointCount := 0
	record := func() {
		if p.expected == nil {
			return
		}
		for key, account := range s.accounts {
			w, ok := account.windows[quota.Window7Day]
			if !ok {
				continue
			}
			points := p.expected[key]
			next := appendWeeklyBalance(points, quota.WeeklyBalancePoint{At: s.now, Remaining: w.remaining})
			pointCount += len(next) - len(points)
			if pointCount > maxTrajectoryPoints {
				p.expected = nil
				return
			}
			p.expected[key] = next
		}
	}
	record()
	for s.now.Before(until) {
		event, ok := nextSimulationEvent(s)
		end := until
		if ok {
			end = event.at
		}
		if end.After(s.now) && resetSimulationDemand(s, quota.Window7Day) > 0 && blockedResetDemandShare(s) > 0 {
			if p.gapAt.IsZero() {
				p.gapAt = s.now
			}
			if p.gapAt.Add(p.gapDuration).Equal(s.now) {
				p.gapDuration += end.Sub(s.now)
			}
		}
		s = advanceSimulationTo(s, end)
		if end.Equal(refillAt) && p.refillWaste == nil {
			p.refillWaste = projectedFreeRefillWaste(s, refillAt)
		}
		if end.Equal(until) {
			record()
			break
		}
		s = processSimulationEvent(s, event)
		record()
	}
	var remaining, weight float64
	for _, key := range sortedSimulationAccountKeys(s) {
		a := s.accounts[key]
		if w, ok := a.windows[quota.Window7Day]; ok {
			remaining += a.multiplier * w.remaining
			weight += a.multiplier
		}
	}
	if weight > 0 {
		p.remaining = remaining / weight
	}
	return p
}

func projectedFreeRefillWaste(state simulationState, at time.Time) *quota.WeeklyRefillWaste {
	var remaining, weight float64
	for _, key := range sortedSimulationAccountKeys(state) {
		account := state.accounts[key]
		w, ok := account.windows[quota.Window7Day]
		if !ok || (!at.Equal(state.globalResetAt) && !at.Equal(w.resetAt)) {
			continue
		}
		remaining += account.multiplier * w.remaining
		weight += account.multiplier
	}
	if weight == 0 {
		return nil
	}
	return &quota.WeeklyRefillWaste{At: at, Percent: int(math.Round(remaining / weight))}
}

// A change to another account's window or an unrelated clock need not break
// this account's line. Keep the two endpoints and its actual changes of slope.
func appendWeeklyBalance(points []quota.WeeklyBalancePoint, next quota.WeeklyBalancePoint) []quota.WeeklyBalancePoint {
	n := len(points)
	if n > 0 && next.At.Equal(points[n-1].At) {
		points[n-1] = next
		return points
	}
	if n >= 2 {
		a, b := points[n-2], points[n-1]
		fraction := float64(b.At.Sub(a.At)) / float64(next.At.Sub(a.At))
		interpolated := a.Remaining + fraction*(next.Remaining-a.Remaining)
		if math.Abs(b.Remaining-interpolated) < 1e-9 {
			points[n-1] = next
			return points
		}
	}
	return append(points, next)
}

func decideWeekly(input ResetScheduleInput, state simulationState, schedule ResetSchedule) *quota.WeeklyPlan {
	plan := &quota.WeeklyPlan{
		AsOf: state.now, Accounts: sortedSimulationAccountKeys(state), GlobalResetAt: state.globalResetAt, ResetAt: map[string]time.Time{},
		ObservedRate: state.observedWeeklyDemand, Event: "natural_weekly",
	}
	for _, a := range input.Accounts {
		w, ok := a.Windows[quota.Window7Day]
		if !ok || !w.ResetAt.After(state.now) {
			return nil
		}
		plan.ResetAt[a.Key] = w.ResetAt
		if plan.Until.IsZero() || w.ResetAt.Before(plan.Until) {
			plan.Until = w.ResetAt
		}
		if w.BurnPctPerS > 0 || w.RateSource == ResetRateObserved || (w.RateSource == ResetRateEWMA && w.Samples >= 2) {
			plan.RateKnown = true
		}
	}
	if plan.Until.IsZero() {
		return nil
	}
	if !state.globalResetAt.IsZero() && !state.globalResetAt.After(plan.Until) {
		plan.Until, plan.Event = state.globalResetAt, "global_weekly"
	}
	firstFreeRefill := plan.Until
	creditAccount, deadline, required, shortfall := weeklyDeadlineAdvice(state)
	// Another account's earlier free refill cannot add eligible work to
	// a binding grant deadline. Show the rate needed for the commitment.
	creditHorizon := !deadline.IsZero() && (!deadline.After(plan.Until) || required > 100 || shortfall > 0)
	plan.RoutePriorities = simulationSpendPriorities(state)
	if len(plan.RoutePriorities) > 0 {
		first := plan.RoutePriorities[0]
		plan.PriorityAccount, plan.PriorityUntil = first.Account, first.Until
		plan.PriorityResetAt, plan.PriorityNatural = first.ResetAt, first.Natural
	}
	if creditHorizon && !deadline.Equal(plan.Until) {
		plan.Until, plan.Event = deadline, "credit_expiry"
		if deadline.Equal(plan.ResetAt[creditAccount]) {
			plan.Event = "natural_weekly"
		}
	}
	base := projectFreeWeeklyAtRefill(state, plan.Until, 100, false, firstFreeRefill)
	plan.FreeGapAt, plan.FreeGapDuration = base.gapAt, base.gapDuration
	if base.gapAt.IsZero() && !creditHorizon {
		// The near refill sets today's pace. It can still leave a gap in
		// the following weekly window when the current workload continues.
		runway := projectFreeWeekly(state, plan.Until.Add(quota.PeriodFor(quota.Window7Day)), 100, false)
		plan.FreeGapAt, plan.FreeGapDuration = runway.gapAt, runway.gapDuration
	}
	if !state.workloadForecastUntil.IsZero() {
		measured := cloneSimulationState(state)
		measured.demandPhases = nil
		measured.totalDemand[quota.Window7Day] = state.observedWeeklyDemand
		measured.resetWorkloadMix = state.observedWeeklyMix
		if projectFreeWeekly(measured, plan.Until, 100, false).gapAt.IsZero() != base.gapAt.IsZero() {
			plan.WorkloadUntil = state.workloadForecastUntil
		}
	}
	if hint := input.DemandHint; hint.Active(state.now) {
		plan.HintUntil = hint.Until
		sustained := cloneSimulationState(state)
		sustained.demandPhases = nil
		sustained.totalDemand[quota.Window7Day] = state.observedWeeklyDemand
		sustained.resetWorkloadMix = state.observedWeeklyMix
		plan.SustainedGapAt = projectFreeWeekly(sustained, plan.Until, 100, false).gapAt
	}
	percent := 100
	maxSafe := func(low, high int) int {
		for high-low > 1 {
			mid := low + (high-low)/2
			if projectFreeWeekly(state, plan.Until, mid, false).gapAt.IsZero() {
				low = mid
			} else {
				high = mid
			}
		}
		return low
	}
	if work := weeklyDemandBetween(state, state.now, plan.Until); work > 0 {
		plan.RateKnown = true
		if base.gapAt.Equal(state.now) {
			plan.Advice = quota.PaceNeedsRefill
		} else if !base.gapAt.IsZero() {
			percent = maxSafe(0, 100)
			plan.Advice = quota.PaceSlowDown
			plan.TargetPct = &percent
		} else {
			plan.Advice = quota.PaceKeep
			// Only allowance replaced at this event creates an opportunity.
			// Capacity surviving a staggered refill remains available later.
			var replaced, total float64
			for _, a := range state.accounts {
				total += a.multiplier
				if plan.Event == "global_weekly" || a.windows[quota.Window7Day].resetAt.Equal(plan.Until) {
					replaced += a.multiplier
				}
			}
			if !creditHorizon && plan.HintUntil.IsZero() && replaced == total && base.remaining >= 1 {
				bound := 100 * (1 + base.remaining*replaced/work)
				if bound < float64(math.MaxInt) {
					if faster := maxSafe(100, int(math.Ceil(bound))+1); faster > 100 {
						percent, plan.Advice = faster, quota.PaceBurnHarder
						plan.TargetPct = &percent
					}
				}
			}
		}
	} else if plan.RateKnown {
		plan.Advice = quota.PaceKeep
	}
	if plan.RateKnown {
		plan.RefillWaste = base.refillWaste
	}
	// A pin commits to a purchase even with quota left. A flexible purchase
	// is necessary at its projected time only if demand would go unserved.
	var firstCredit time.Time
	for _, item := range schedule.Items {
		if item.UseAt.IsZero() {
			continue
		}
		if firstCredit.IsZero() || item.UseAt.Before(firstCredit) {
			firstCredit = item.UseAt
		}
		c := state.credits[item.creditRef()]
		if c.fixedAt != nil {
			if plan.PinnedCreditAt.IsZero() || item.UseAt.Before(plan.PinnedCreditAt) {
				plan.PinnedCreditAt, plan.PinnedCreditAccount, plan.PinnedCreditID = item.UseAt, item.AccountKey, item.CreditID
			}
			continue
		}
		if item.AvoidedGapSec == 0 && !item.UseAt.Equal(plan.FreeGapAt) {
			continue
		}
		if plan.CreditAt.IsZero() || item.UseAt.Before(plan.CreditAt) {
			plan.CreditAt, plan.CreditAccount, plan.CreditID = item.UseAt, item.AccountKey, item.CreditID
			plan.CreditExpiry = time.Time{}
			if c.expiresAt != nil {
				plan.CreditExpiry = *c.expiresAt
			}
		}
	}
	// An expiring grant can require faster eligible work before the next
	// free refill. It never converts a later, optional grant into free supply.
	if creditHorizon {
		plan.Shortfall = shortfall
		if shortfall > 0 {
			drains := weeklyDrains(state)
			plan.ShortfallBy = drains[len(drains)-1].by
		}
		if required != 0 {
			percent = required
			plan.TargetPct = &percent
			plan.Advice = quota.PaceKeep
			if required > 100 {
				plan.Advice = quota.PaceBurnHarder
			}
		}
	}
	advised := projectFreeWeekly(state, plan.Until, percent, true)
	plan.RemainingAtRefill, plan.Expected = advised.remaining, advised.expected
	requiredIncrease := creditHorizon && required > 100
	if plan.Advice != quota.PaceNeedsRefill && (!plan.HintUntil.IsZero() || !state.workloadForecastUntil.IsZero() || len(input.DemandPhases) > 0 || (requiredIncrease && !hasMeasuredWeeklyRate(input))) {
		reportWeeklyRateTargets(plan, input, state, percent, creditHorizon && required > 0)
	}
	if creditHorizon {
		plan.CreditPaceFeasibility = weeklyCreditPaceFeasibility(plan, state, required)
		if plan.CreditPaceFeasibility == quota.CreditPaceWindowLimited {
			plan.PaceTargets, plan.TargetPct = nil, nil
			if plan.Advice != quota.PaceNeedsRefill {
				plan.Advice = ""
			}
			if !hasMeasuredWeeklyRate(input) {
				plan.RateKnown, plan.ObservedRate = false, 0
			}
		}
	}
	if phase := schedule.NextPace; phase != nil && !firstCredit.IsZero() {
		// A continuing slowdown can spend the remaining quota at a lower
		// rate before the first credit. Publish the assumption behind that date.
		beforeCredit := firstCredit.Equal(plan.CreditAt) && phase.From.Equal(state.now) &&
			phase.From.Before(firstCredit) && !phase.Until.Before(firstCredit)
		if beforeCredit {
			plan.Expected = projectFreeWeekly(state, firstCredit, phase.Percent, true).expected
		}
		switch {
		case beforeCredit || (!phase.From.Before(firstCredit) && len(plan.PaceTargets) > 0):
			plan.CreditPaceTargets = weeklyRateTargets(state, phase.From, phase.Until, phase.Percent, false)
		case !phase.From.Before(firstCredit):
			plan.NextPace = phase
		}
	}
	return plan
}

// The simulator scales forecast demand. A hint or a workload phase can put
// that forecast above or below the throughput actually observed.
func weeklyCreditPaceFeasibility(plan *quota.WeeklyPlan, state simulationState, required int) quota.CreditPaceFeasibility {
	if required > 0 && len(plan.PaceTargets) == 0 {
		if required > 100 {
			return quota.CreditPaceUnverified
		}
		return ""
	}
	drains := weeklyDrains(state)
	for len(drains) > 0 && drains[len(drains)-1].by.After(plan.Until) {
		drains = drains[:len(drains)-1]
	}
	if required == 0 {
		if plan.Shortfall > 0 && !shortWindowsCanCoverDrains(state, drains) {
			return quota.CreditPaceWindowLimited
		}
		return ""
	}
	for _, target := range plan.PaceTargets {
		if target.Rate <= 0 || (plan.RateKnown && target.Rate <= plan.ObservedRate*(1+1e-10)) {
			continue
		}
		if required > 100 {
			return quota.CreditPaceUnverified
		}
		if len(drains) > 0 && plan.RateKnown {
			// A larger workload hint alone does not make acceleration
			// necessary. Test the same commitments at measured demand.
			measured := cloneSimulationState(state)
			measured.demandPhases = nil
			measured.totalDemand[quota.Window7Day] = state.observedWeeklyDemand
			measured.resetWorkloadMix = state.observedWeeklyMix
			if gatedWeeklyShortfall(measured, drains, 100, true) > 0 {
				return quota.CreditPaceUnverified
			}
		}
		break
	}
	return ""
}

// weeklyPlanForResults provides free-refill advice without granting recovery
// authority when no matching published portfolio decision exists.
func weeklyPlanForResults(results []quota.Result, now time.Time) *quota.WeeklyPlan {
	return refreshWeeklyPlanForResults(results, now, nil)
}

func refreshWeeklyPlanForResults(results []quota.Result, now time.Time, previous *quota.WeeklyPlan) *quota.WeeklyPlan {
	// A report cache entry covers the entire provider. Anchor estimated
	// consumption to that observation so rereading it cannot extend runway.
	reportAt := now
	if len(results) > 0 && results[0].CacheAge > 0 {
		now = now.Add(-time.Duration(results[0].CacheAge) * time.Second)
	}
	input := ResetScheduleInput{Now: now, AdaptivePace: true}
	// A changed balance invalidates projected credit dates, but protection
	// still applies to the same account and window until its next refill.
	priorWindows := make(map[string]map[quota.WindowName]quota.ResetScheduleWindowInput)
	if previous != nil && previous.ScopeInputs != nil {
		for _, account := range previous.ScopeInputs.Accounts {
			priorWindows[account.Key] = account.Windows
		}
	}
	var hint *quota.DemandHint
	var keys []string
	for _, r := range results {
		if !r.IsUsable() || r.CacheAge != results[0].CacheAge {
			return nil
		}
		if r.CacheAge > 0 && (!r.CachedWeeklyBalance || r.Error != nil || r.Windows[quota.Window7Day].ResetAtUnix <= reportAt.Unix()) {
			return nil
		}
		m, ok := provider.CodexUsageMultiplier(r.Plan, r.RateLimitTier)
		if !ok {
			return nil
		}
		key := r.AccountKey
		if key == "" {
			key = r.AccountID
		}
		if key == "" {
			key = r.Email
		}
		keys = append(keys, key)
		if hint == nil && r.BankedResets != nil {
			hint = r.BankedResets.DemandHint
		}
		a := ResetScheduleAccountInput{Key: key, Multiplier: m, Windows: map[quota.WindowName]ResetScheduleWindowInput{}}
		for _, name := range sharedResetWindows() {
			w, exists := r.Windows[name]
			if !exists {
				continue
			}
			period := quota.PeriodFor(name)
			start, _ := r.BankedResets.WindowBounds(name, w, now.Unix())
			rate, known := w.PlanningBurnRate(w.ResetAtUnix-start, now.Unix())
			source := ResetRateCycleAverage
			if known && w.RecentBurnRate != nil {
				source = ResetRateObserved
			}
			window := ResetScheduleWindowInput{RemainingPct: w.RemainingPercent(), ResetAt: time.Unix(w.ResetAtUnix, 0).UTC(), Period: period, BurnPctPerS: rate, RateSource: source, WorkloadForecast: w.WorkloadForecast, EligibleAccounts: r.WeeklyEligibleAccounts}
			old := priorWindows[key][name]
			if !old.ReserveReleased && old.ResetAt.Equal(window.ResetAt) {
				window.ReservePct = old.ReservePct
			}
			a.Windows[name] = window
		}
		if f := r.BankedResets; f != nil && f.GlobalResetAtUnix > now.Unix() {
			at := time.Unix(f.GlobalResetAtUnix, 0).UTC()
			if input.GlobalResetAt.IsZero() || at.Before(input.GlobalResetAt) {
				input.GlobalResetAt = at
			}
		}
		input.Accounts = append(input.Accounts, a)
	}
	if hint.Active(now) && hint.Active(reportAt) {
		input.DemandHint = hint.ForAccounts(keys)
	}
	input.Workloads = ObservedResetWorkloads(input.Accounts)
	s, blocks := normaliseResetScheduleInput(input)
	if len(blocks) > 0 {
		return nil
	}
	if hasExternalWeeklyWorkload(results, keys) {
		free := &quota.WeeklyPlan{AsOf: now, GlobalResetAt: s.globalResetAt, ResetAt: make(map[string]time.Time, len(keys))}
		for _, a := range input.Accounts {
			at := a.Windows[quota.Window7Day].ResetAt
			if !at.After(now) {
				return nil
			}
			free.ResetAt[a.Key] = at
		}
		return scopedWeeklyPlan(free, keys)
	}
	plan := decideWeekly(input, s, ResetSchedule{})
	if plan != nil {
		plan.DriftPct = previous.DriftAt(now, input.GlobalResetAt, input.Accounts)
	}
	return plan
}
