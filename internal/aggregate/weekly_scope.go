package aggregate

import (
	"maps"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// Capture only decisions the committed planner was authorised to consider.
// The CLI projects these observations without searching for new redemptions.
func weeklyScopeInputs(input ResetScheduleInput, state simulationState, schedule ResetSchedule) *quota.WeeklyScopeInputs {
	scope := &quota.WeeklyScopeInputs{Workloads: state.observedWeeklyMix.workloads, NextAccount: state.nextAccountKey, Hint: input.DemandHint, UnscopedPhases: len(input.DemandPhases) > 0}
	for _, a := range input.Accounts {
		a.Email, a.AccountID = "", ""
		// Eligibility is retained once in the classified workload.
		a.Windows = maps.Clone(a.Windows)
		for name, w := range a.Windows {
			w.EligibleAccounts = nil
			a.Windows[name] = w
		}
		a.Credits = slices.DeleteFunc(slices.Clone(a.Credits), func(c ResetScheduleCreditInput) bool {
			_, allowed := state.credits[ResetScheduleCreditRef{a.Key, c.ID}]
			return !allowed
		})
		scope.Accounts = append(scope.Accounts, a)
	}
	for _, item := range schedule.Items {
		credit, allowed := state.credits[item.creditRef()]
		if allowed && !item.UseAt.IsZero() {
			scope.Actions = append(scope.Actions, quota.WeeklyCreditAction{AccountKey: item.AccountKey, CreditID: item.CreditID, At: item.UseAt, Fixed: credit.fixedAt != nil, ExpiresAt: credit.expiresAt, AvoidedGapSec: item.AvoidedGapSec})
		}
	}
	return scope
}

// A class spanning this pool and another competes for shared capacity. Its
// rate cannot be assigned to both views in full. Preserve the known physical
// balances, free refill, and committed credit dates until demand is separable.
func scopeWorkloads(classes []ResetWorkload, keys []string) ([]ResetWorkload, bool) {
	if len(classes) == 0 {
		return nil, false
	}
	var scoped []ResetWorkload
	for _, class := range classes {
		if class.BurnUnitsPerS == 0 {
			continue
		}
		var inside int
		for _, key := range class.EligibleAccounts {
			if slices.Contains(keys, key) {
				inside++
			}
		}
		if inside == 0 {
			continue
		}
		if inside < len(class.EligibleAccounts) {
			return nil, false
		}
		scoped = append(scoped, class)
	}
	return scoped, true
}

func limitedWeeklyPlan(p *quota.WeeklyPlan, keys []string) *quota.WeeklyPlan {
	limited := &quota.WeeklyPlan{Revision: p.Revision, AsOf: p.AsOf, GlobalResetAt: p.GlobalResetAt, Accounts: keys, ResetAt: map[string]time.Time{}, LimitedScope: true, Event: "natural_weekly"}
	for _, key := range keys {
		at := p.ResetAt[key]
		if at.IsZero() {
			return nil
		}
		limited.ResetAt[key] = at
		if limited.Until.IsZero() || at.Before(limited.Until) {
			limited.Until = at
		}
	}
	if !p.GlobalResetAt.IsZero() && !p.GlobalResetAt.After(limited.Until) {
		limited.Until, limited.Event = p.GlobalResetAt, "global_weekly"
	}
	// Publications predating scoped inputs can still describe a known action.
	if slices.Contains(keys, p.CreditAccount) {
		limited.CreditAccount, limited.CreditID, limited.CreditAt, limited.CreditExpiry = p.CreditAccount, p.CreditID, p.CreditAt, p.CreditExpiry
	}
	if slices.Contains(keys, p.PinnedCreditAccount) {
		limited.PinnedCreditAccount, limited.PinnedCreditID, limited.PinnedCreditAt = p.PinnedCreditAccount, p.PinnedCreditID, p.PinnedCreditAt
	}
	return limited
}

func scopedWeeklyPlan(p *quota.WeeklyPlan, keys []string) *quota.WeeklyPlan {
	limited := limitedWeeklyPlan(p, keys)
	scope := p.ScopeInputs
	if limited == nil || scope == nil {
		return limited
	}
	input := ResetScheduleInput{Now: p.AsOf, GlobalResetAt: p.GlobalResetAt, AdaptivePace: true, Constraints: &ResetScheduleConstraints{}}
	if slices.Contains(keys, scope.NextAccount) {
		input.Constraints.NextAccountKey = scope.NextAccount
	}
	var schedule ResetSchedule
	for _, a := range scope.Accounts {
		if !slices.Contains(keys, a.Key) {
			continue
		}
		weekly, ok := a.Windows[quota.Window7Day]
		if !ok || a.Multiplier <= 0 || !weekly.ResetAt.Equal(limited.ResetAt[a.Key]) {
			return limited
		}
		input.Accounts = append(input.Accounts, a)
		for _, c := range a.Credits {
			input.Constraints.AllowedCredits = append(input.Constraints.AllowedCredits, ResetScheduleCreditRef{a.Key, c.ID})
		}
	}
	if len(input.Accounts) != len(keys) {
		return limited
	}
	for _, act := range scope.Actions {
		if !slices.Contains(keys, act.AccountKey) {
			continue
		}
		schedule.Items = append(schedule.Items, ResetScheduleItem{AccountKey: act.AccountKey, CreditID: act.CreditID, UseAt: act.At, AvoidedGapSec: act.AvoidedGapSec})
		if act.Fixed {
			input.Constraints.FixedUses = append(input.Constraints.FixedUses, ResetScheduleFixedUse{act.AccountKey, act.CreditID, act.At})
			if limited.PinnedCreditAt.IsZero() || act.At.Before(limited.PinnedCreditAt) {
				limited.PinnedCreditAccount, limited.PinnedCreditID, limited.PinnedCreditAt = act.AccountKey, act.CreditID, act.At
			}
		} else if act.AvoidedGapSec > 0 && (limited.CreditAt.IsZero() || act.At.Before(limited.CreditAt)) {
			limited.CreditAccount, limited.CreditID, limited.CreditAt = act.AccountKey, act.CreditID, act.At
			limited.CreditExpiry = time.Time{}
			if act.ExpiresAt != nil {
				limited.CreditExpiry = *act.ExpiresAt
			}
		}
	}
	var known bool
	input.Workloads, known = scopeWorkloads(scope.Workloads, keys)
	if len(scope.Workloads) == 0 {
		// Measured zero on every physical account proves idle demand even
		// though there were no turns from which to classify a route.
		known = !slices.ContainsFunc(scope.Accounts, func(a ResetScheduleAccountInput) bool {
			w, ok := a.Windows[quota.Window7Day]
			return !ok || w.RateSource != ResetRateObserved || w.BurnPctPerS != 0 || w.WorkloadForecast != nil
		})
	}
	if !known || scope.UnscopedPhases {
		return limited
	}
	if h := scope.Hint; h.Active(input.Now) {
		if _, known = scopeWorkloads(h.Workloads, keys); !known {
			return limited
		}
		input.DemandHint = h.ForAccounts(keys)
		if input.DemandHint == nil {
			return limited
		}
	}
	// The physical-origin rate is not necessarily the workload eligible to
	// run here. Source weekly demand from the classified allocation.
	for i, a := range input.Accounts {
		windows := maps.Clone(a.Windows)
		w := windows[quota.Window7Day]
		w.BurnPctPerS, w.RateSource = 0, ResetRateObserved
		for _, class := range input.Workloads {
			if class.AccountKey == a.Key {
				w.BurnPctPerS += class.BurnUnitsPerS / float64(a.Multiplier)
			}
		}
		if w.BurnPctPerS == 0 {
			w.WorkloadForecast = nil
		}
		windows[quota.Window7Day] = w
		input.Accounts[i].Windows = windows
	}
	state, blocks := normaliseResetScheduleInput(input)
	if len(blocks) > 0 {
		return limited
	}
	state.observedWeeklyDemand = state.observedWeeklyMix.classifiedWeeklyDemand
	projected := decideWeekly(input, state, schedule)
	if projected == nil {
		return limited
	}
	projected.Revision = p.Revision
	return projected
}
