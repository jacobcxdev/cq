package aggregate

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
)

type acctInfo struct {
	result     quota.Result
	multiplier int
}

// Compute calculates aggregate pace across eligible accounts. Codex weekly
// planning also supports a single usable account.
//
// burnRates supplies per-account EWMA burn rates for the gauge math; a nil
// or empty map causes the gauge to cold-start (GaugePos = -1).
func Compute(results []quota.Result, nowEpoch int64, providerID string, burnRates history.BurnRates) (map[quota.WindowName]quota.AggregateResult, *AccountSummary) {
	var valid []quota.Result
	for _, r := range results {
		if providerID == string(provider.Grok) || providerID == string(provider.ZAI) {
			// Legacy and current plans do not have interchangeable
			// allowances. An unknown tier must not silently become 1x.
			if _, known := quota.ParseMultiplier(r.RateLimitTier); !known {
				continue
			}
		}
		if r.IsUsable() {
			valid = append(valid, r)
		}
	}
	if len(valid) == 0 {
		return nil, nil
	}
	if len(valid) == 1 {
		if _, weekly := valid[0].Windows[quota.Window7Day]; providerID != string(provider.Codex) || !weekly {
			return nil, nil
		}
	}
	if providerID == string(provider.Codex) {
		valid = ReconcileWeeklyObservations(valid, time.Unix(nowEpoch, 0))
	}

	accounts := make([]acctInfo, 0, len(valid))
	totalMulti := 0
	var globalResetAt int64
	windowSet := make(map[quota.WindowName]struct{})
	for _, r := range valid {
		m := quota.ExtractMultiplier(r.RateLimitTier)
		if providerID == string(provider.Codex) {
			var known bool
			m, known = provider.CodexUsageMultiplier(r.Plan, r.RateLimitTier)
			if !known {
				return nil, nil
			}
			r.BankedResets = r.BankedResets.WithWeeklyUsage(r.Windows[quota.Window7Day], nowEpoch)
			if f := r.BankedResets; f != nil && f.GlobalResetAtUnix > nowEpoch &&
				(globalResetAt == 0 || f.GlobalResetAtUnix < globalResetAt) {
				globalResetAt = f.GlobalResetAtUnix
			}
		}
		accounts = append(accounts, acctInfo{result: r, multiplier: m})
		totalMulti += m
		for winName := range r.Windows {
			if quota.IsAggregable(winName) {
				windowSet[winName] = struct{}{}
			}
		}
	}

	labelResults := valid
	displayProvider := provider.ID(providerID)
	if displayProvider == provider.Codex || displayProvider == provider.Claude {
		labelResults = append([]quota.Result(nil), valid...)
		for i := range labelResults {
			labelResults[i].Plan = provider.PlanDisplayLabel(displayProvider, labelResults[i].Plan)
			if displayProvider == provider.Codex {
				labelResults[i].RateLimitTier = fmt.Sprintf("codex_usage_%dx", accounts[i].multiplier)
			}
		}
	}
	summary := &AccountSummary{
		Count:      len(accounts),
		TotalMulti: totalMulti,
		Label:      BuildLabel(labelResults),
	}

	windowNames := make([]quota.WindowName, 0, len(windowSet))
	for winName := range windowSet {
		windowNames = append(windowNames, winName)
	}
	windowNames = quota.OrderedWindowNames(windowNames)

	agg := make(map[quota.WindowName]quota.AggregateResult)
	for _, winName := range windowNames {
		periodS := int64(quota.PeriodFor(winName).Seconds())
		windowAccounts := accounts
		var plan *quota.WeeklyPlan
		var legacy bool
		if providerID == string(provider.Codex) && winName == quota.Window7Day {
			plan, legacy = weeklyReportDecision(valid, time.Unix(nowEpoch, 0))
			if plan != nil && plan.LimitedScope {
				windowAccounts = poolBaselineAccounts(accounts)
			}
		}
		result, ok := computeWindow(winName, periodS, windowAccounts, nowEpoch, providerID, burnRates, globalResetAt)
		if !ok {
			continue
		}
		result.LegacyResetForecast = legacy
		if plan != nil {
			applyWeeklyDecision(&result, plan, nowEpoch)
		}
		agg[winName] = result
	}

	if len(agg) == 0 {
		return nil, nil
	}
	return agg, summary
}

// The ordinary pool estimate can use its quota observations and fixed
// refills. A conditional portfolio date depends on unattributed future load.
func poolBaselineAccounts(accounts []acctInfo) []acctInfo {
	baseline := slices.Clone(accounts)
	for i, a := range baseline {
		f := a.result.BankedResets
		if f == nil || f.WeeklyPlan == nil || len(f.ScheduledAtUnix) == 0 {
			continue
		}
		filtered := *f
		filtered.ScheduledAtUnix = slices.DeleteFunc(slices.Clone(f.ScheduledAtUnix), func(at int64) bool {
			return weeklyPinID(f.WeeklyPlan, a.result.AccountKey, time.Unix(at, 0)) == ""
		})
		baseline[i].result.BankedResets = &filtered
	}
	return baseline
}

// A stored decision covers one physical account set. An overlapping pool
// reuses its eligible demand classes and committed credits.
func weeklyReportDecision(results []quota.Result, now time.Time) (*quota.WeeklyPlan, bool) {
	var published *quota.WeeklyPlan
	var keys []string
	var haveDates, havePublished, mismatch bool
	for _, r := range results {
		keys = append(keys, r.AccountKey)
		if r.BankedResets == nil {
			mismatch = true
			continue
		}
		haveDates = haveDates || len(r.BankedResets.ScheduledAtUnix) > 0
		plan := r.BankedResets.WeeklyPlan
		if plan == nil && r.BankedResets.PreviousWeeklyPlan != nil {
			plan = r.BankedResets.PreviousWeeklyPlan
			mismatch = true
		}
		if plan == nil {
			mismatch = true
			continue
		}
		havePublished = true
		if published != nil && (plan.Revision != published.Revision || !plan.AsOf.Equal(published.AsOf)) {
			mismatch = true
		}
		published = plan
	}
	if published != nil && !mismatch && published.AsOf.Unix() <= now.Unix() && published.Until.After(now) {
		slices.Sort(keys)
		scope := slices.Clone(published.Accounts)
		slices.Sort(scope)
		if keys[0] != "" && len(slices.Compact(slices.Clone(keys))) == len(keys) {
			if slices.Equal(keys, scope) {
				return published, false
			}
			if len(keys) < len(scope) && !slices.ContainsFunc(keys, func(key string) bool { return !slices.Contains(scope, key) }) {
				if scoped := scopedWeeklyPlan(published, keys); scoped != nil && scoped.Until.After(now) {
					return scoped, false
				}
			}
		}
	}
	if !havePublished && haveDates {
		// A retained schedule with dates alone cannot distinguish a pin
		// from projected flexible depletion. Label this compatibility view.
		return nil, true
	}
	current := refreshWeeklyPlanForResults(results, now, published)
	if current != nil && published != nil && len(keys) < len(published.Accounts) {
		// The changed observation invalidates the portfolio's committed dates.
		// The pool still shares demand that its own rows cannot attribute.
		current = &quota.WeeklyPlan{AsOf: current.AsOf, Accounts: current.Accounts, ResetAt: current.ResetAt,
			Event: current.Event, Until: current.Until, GlobalResetAt: current.GlobalResetAt, LimitedScope: true}
	}
	if current != nil && published != nil {
		for _, r := range results {
			if f := r.BankedResets; f != nil && f.PreviousWeeklyPlan != nil && len(f.ScheduledAtUnix) > 0 {
				at := time.Unix(f.ScheduledAtUnix[0], 0).UTC()
				if current.PinnedCreditAt.IsZero() || at.Before(current.PinnedCreditAt) {
					current.PinnedCreditAt, current.PinnedCreditAccount, current.PinnedCreditID = at, r.AccountKey, weeklyPinID(published, r.AccountKey, at)
				}
			}
		}
	}
	return current, false
}

func weeklyObservationMatches(plan *quota.WeeklyPlan, r quota.Result, now time.Time) bool {
	shared := r.BankedResets != nil && r.BankedResets.SharedWeeklyPlan
	w, ok := r.Windows[quota.Window7Day]
	if !ok || (r.CacheAge > 0 && !shared && !r.CachedWeeklyBalance) || plan.AsOf.Unix() > now.Unix() || !plan.Until.After(now) || plan.ResetAt[r.AccountKey].Unix() != w.ResetAtUnix {
		return false
	}
	// The first point is the measured balance before any forecast demand.
	// The compact scope inputs retain it when a large trajectory was omitted.
	if points := plan.Expected[r.AccountKey]; len(points) > 0 && points[0].At.Equal(plan.AsOf) {
		return points[0].Remaining == w.RemainingPercent()
	}
	if plan.ScopeInputs != nil {
		for _, a := range plan.ScopeInputs.Accounts {
			if a.Key == r.AccountKey {
				observed, ok := a.Windows[quota.Window7Day]
				return ok && observed.RemainingPct == w.RemainingPercent()
			}
		}
	}
	return r.CacheAge == 0 && plan.AsOf.Unix() == now.Unix()
}

// ReconcileWeeklyObservations drops portfolio-wide conditional dates when
// any member's fresh balance contradicts the published starting point.
// Pool reports then retain only the projections supported by the new snapshot.
func ReconcileWeeklyObservations(results []quota.Result, now time.Time) []quota.Result {
	var stale bool
	for _, r := range results {
		if f := r.BankedResets; f != nil && f.WeeklyPlan != nil && !weeklyObservationMatches(f.WeeklyPlan, r, now) {
			stale = true
			break
		}
	}
	if !stale {
		return results
	}
	rows := slices.Clone(results)
	for i := range rows {
		if f := rows[i].BankedResets; f != nil && f.WeeklyPlan != nil {
			next := *f
			next.PreviousWeeklyPlan, next.WeeklyPlan = f.WeeklyPlan, nil
			next.ScheduledAtUnix = nil
			// Keep fixed actions that the executor still lists as pending for
			// this allowance. Only projected flexible uses depend on its burn.
			if f.WeeklyPlan.ResetAt[rows[i].AccountKey].Unix() == rows[i].Windows[quota.Window7Day].ResetAtUnix {
				for _, unix := range f.ScheduledAtUnix {
					if unix < now.Unix() {
						continue
					}
					if weeklyPinID(f.WeeklyPlan, rows[i].AccountKey, time.Unix(unix, 0)) != "" {
						next.ScheduledAtUnix = append(next.ScheduledAtUnix, unix)
					} else {
						next.EarlierScheduledAtUnix = append(next.EarlierScheduledAtUnix, unix)
					}
				}
			}
			rows[i].BankedResets = &next
		}
	}
	return rows
}

func weeklyPinID(p *quota.WeeklyPlan, key string, at time.Time) string {
	if p.PinnedCreditAccount == key && p.PinnedCreditAt.Unix() == at.Unix() {
		return p.PinnedCreditID
	}
	if p.ScopeInputs != nil {
		for _, action := range p.ScopeInputs.Actions {
			if action.Fixed && action.AccountKey == key && action.At.Unix() == at.Unix() {
				return action.CreditID
			}
		}
	}
	return ""
}

func applyWeeklyDecision(result *quota.AggregateResult, plan *quota.WeeklyPlan, now int64) {
	result.WeeklyPlan = plan
	result.PaceAdvice, result.PaceTargetPct = plan.PaceAdviceAt(now)
	if plan.LimitedScope {
		// No pool-specific pace target is supported. Retain the ordinary
		// burn metrics already calculated from the pool's own observations.
		if refill := plan.Until.Unix(); refill > now && (result.NextRefillAtUnix <= now || refill < result.NextRefillAtUnix) {
			result.NextRefillAtUnix = refill
		}
		return
	}
	result.NextRefillAtUnix = plan.Until.Unix()
	if plan.Event == "credit_expiry" {
		result.NextRefillAtUnix = 0 // An expiry deadline does not replenish quota.
	}
	remaining := int(math.Round(plan.RemainingAtRefill))
	result.RemainingAtNextResetPct = &remaining
	result.GapStartS, result.GapDurationS, result.Burndown = 0, 0, 0
	if !plan.FreeGapAt.IsZero() {
		result.GapStartS = max(0, plan.FreeGapAt.Unix()-now)
		result.GapDurationS = int64(plan.FreeGapDuration / time.Second)
		result.Burndown = result.GapStartS
	}
	if plan.DriftPct != nil {
		result.PaceDiff = *plan.DriftPct
		result.ExpectedPct = result.RemainingPct - result.PaceDiff
	}

	if waste := plan.RefillWaste; waste != nil && waste.At.Unix() > now {
		// A pinned credit can replace this window earlier. A projected
		// flexible credit is separate from the free allowance forecast.
		earlierPin := result.NextRefillWasteAtUnix > now &&
			result.NextRefillWasteAtUnix == plan.PinnedCreditAt.Unix() &&
			result.NextRefillWasteAtUnix < waste.At.Unix()
		if !earlierPin {
			percent := waste.Percent
			result.NextRefillWastePct, result.NextRefillWasteAtUnix = &percent, waste.At.Unix()
		}
	}
	if result.PaceTargetPct != nil && *result.PaceTargetPct > 0 {
		result.GaugeRatio = 100 / float64(*result.PaceTargetPct)
		result.GaugePos = posFromRho(result.GaugeRatio)
		if phase := plan.PreCreditPace(now); phase != nil && phase.Rate > 0 && plan.ObservedRate > 0 {
			result.GaugeRatio = plan.ObservedRate / phase.Rate
		} else if phase == nil && plan.RateKnown && plan.ObservedRate > 0 && len(plan.PaceTargets) != 0 && plan.PaceTargets[0].Rate > 0 {
			// Phased plans already carry the exact target and denominator.
			// Use them for the wider marker while preserving the old bucket.
			result.GaugeRatio = plan.ObservedRate / plan.PaceTargets[0].Rate
		}
	} else if result.PaceAdvice == quota.PaceKeep {
		result.GaugePos, result.GaugeRatio = 3, 1
	}
	result.GaugeOverride = ""
	if result.GapDurationS > 0 && float64(result.GapStartS) < imminentThresholdFor(quota.Window7Day) {
		result.GaugeOverride = "imminent_block"
	}
}

func computeWindow(winName quota.WindowName, periodS int64, accounts []acctInfo, nowEpoch int64, providerID string, burnRates history.BurnRates, globalResetAt int64) (quota.AggregateResult, bool) {
	var sumRemaining, sumExpected, sumWeight float64
	var nextNaturalRefill int64
	// Burndown: weighted remaining capacity / weighted selected burn rate.
	var burnNum, burnDen float64
	var sustainAccounts []acctInfo

	allWeeklyExhausted := quota.BaseWindow(winName) == quota.Window5Hour && allWeeklyExhaustedForSession(accounts, winName)

	for _, a := range accounts {
		w, ok := a.result.Windows[winName]
		if !ok {
			continue
		}
		weight := float64(a.multiplier)
		pct := float64(w.RemainingPct)
		weeklyGated := false

		if quota.BaseWindow(winName) == quota.Window5Hour {
			if weeklyExhausted(a.result, winName) {
				if !allWeeklyExhausted {
					continue
				}
				pct = 0
				weeklyGated = true
			}
		}

		// Only observed clocks count. A weekly lock prevents the short refill
		// from restoring usable capacity.
		shortRefill := providerID == string(provider.ZAI) && winName == quota.Window5Hour && !weeklyGated
		if (winName == quota.Window7Day || shortRefill) && w.ResetAtUnix > nowEpoch &&
			(nextNaturalRefill == 0 || w.ResetAtUnix < nextNaturalRefill) {
			nextNaturalRefill = w.ResetAtUnix
		}
		if w.ResetAtUnix <= 0 && periodS > 0 {
			w.ResetAtUnix = quota.DefaultResetEpoch(periodS, nowEpoch)
		}

		elapsed := windowElapsed(w, periodS, nowEpoch)
		burnPeriod := periodS
		var expected float64
		if weeklyGated {
			expected = 0
		} else if w.ResetAtUnix > 0 && periodS > 0 {
			expected = 100.0 - (elapsed * 100.0 / float64(periodS))
		} else {
			expected = pct
		}
		if providerID == string(provider.Codex) && !weeklyGated && w.ResetAtUnix > nowEpoch &&
			(a.result.BankedResets != nil || (winName == quota.Window7Day && globalResetAt > nowEpoch)) {
			start, next := a.result.BankedResets.WindowBounds(winName, w, nowEpoch)
			if winName == quota.Window7Day && globalResetAt > nowEpoch {
				next = min(next, globalResetAt)
			}
			if start <= nowEpoch && next > nowEpoch {
				expected = 100 * float64(next-nowEpoch) / float64(next-start)
				burnPeriod = w.ResetAtUnix - start
			}
		}

		sumRemaining += pct * weight
		sumExpected += expected * weight
		sumWeight += weight

		rate := w.BurnRate(burnPeriod, nowEpoch)
		if !weeklyGated && w.RemainingPercent() > 0 && rate > 0 {
			burnNum += w.RemainingPercent() * weight
			burnDen += rate * weight
		}
		if !weeklyGated {
			sustainAccounts = append(sustainAccounts, a)
		}
	}

	if sumWeight == 0 {
		return quota.AggregateResult{}, false
	}

	aggRemaining := int(math.Round(sumRemaining / sumWeight))
	aggExpected := int(math.Round(sumExpected / sumWeight))
	result := quota.AggregateResult{
		RemainingPct:            aggRemaining,
		ExpectedPct:             aggExpected,
		PaceDiff:                aggRemaining - aggExpected,
		NextNaturalRefillAtUnix: nextNaturalRefill,
	}

	if burnDen > 0 {
		result.Burndown = int64(math.Round(burnNum / burnDen))
	}

	result.Sustainability = computeSustainability(sustainAccounts, winName, periodS, nowEpoch)
	if allWeeklyExhausted {
		result.Sustainability = 0
	}

	gi := computeGaugeInfo(accounts, winName, periodS, nowEpoch, providerID, burnRates)
	result.GaugePos = gi.Pos
	result.GaugeRatio = gi.Ratio
	result.GaugeOverride = gi.Override
	if gi.GapStart >= 0 {
		result.GapStartS = int64(math.Round(gi.GapStart))
		result.GapDurationS = int64(math.Round(gi.GapDuration))
	}
	if gi.WastedPct > 0 {
		result.WastedPct = int(math.Round(gi.WastedPct * 100))
	}
	if gi.WasteDeadline >= 0 {
		result.WasteDeadlineS = int64(math.Round(gi.WasteDeadline))
	}
	if providerID == string(provider.Codex) {
		applyBankedResetForecast(&result, accounts, winName, periodS, nowEpoch, globalResetAt)
	}

	return result, true
}

func allWeeklyExhaustedForSession(accounts []acctInfo, winName quota.WindowName) bool {
	hasSessionData := false
	for _, a := range accounts {
		if _, ok := a.result.Windows[winName]; !ok {
			continue
		}
		hasSessionData = true
		if !weeklyExhausted(a.result, winName) {
			return false
		}
	}
	return hasSessionData
}

// weeklyExhausted returns true when the matching 7-day window is at 0%.
// Bucket-scoped 5h windows are gated by their matching bucket-scoped 7d
// window when present, otherwise they fall back to the shared 7d window.
func weeklyExhausted(result quota.Result, winName quota.WindowName) bool {
	base := quota.BaseWindow(winName)
	if base != quota.Window5Hour {
		return false
	}

	gateName := quota.Window7Day
	if bucket := quota.WindowBucket(winName); bucket != "" {
		bucketGate := quota.WindowName("7d:" + bucket)
		if _, ok := result.Windows[bucketGate]; ok {
			gateName = bucketGate
		}
	}

	w, ok := result.Windows[gateName]
	if !ok {
		return false
	}
	return w.RemainingPct <= 0
}

func windowElapsed(w quota.Window, periodS int64, nowEpoch int64) float64 {
	if w.ResetAtUnix <= 0 || periodS <= 0 {
		return 0
	}

	elapsed := float64(periodS - (w.ResetAtUnix - nowEpoch))
	if elapsed < 0 {
		return 0
	}
	if elapsed > float64(periodS) {
		return float64(periodS)
	}
	return elapsed
}
