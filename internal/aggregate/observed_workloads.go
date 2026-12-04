package aggregate

import (
	"slices"

	"github.com/jacobcxdev/cq/internal/quota"
)

// ObservedResetWorkloads counts each measured physical rate once, restricted
// to eligible accounts within the requested portfolio. Partial attribution
// leaves the portfolio on its ordinary pooled baseline.
func ObservedResetWorkloads(accounts []ResetScheduleAccountInput) []ResetWorkload {
	weekly := make(map[string]bool, len(accounts))
	for _, account := range accounts {
		_, weekly[account.Key] = account.Windows[quota.Window7Day]
	}
	var classes []ResetWorkload
	for _, account := range accounts {
		w, ok := account.Windows[quota.Window7Day]
		if !ok || (w.BurnPctPerS == 0 && (w.RateSource == ResetRateObserved || w.RemainingPct == 100)) {
			continue
		}
		if w.RateSource != ResetRateObserved || !slices.Contains(w.EligibleAccounts, account.Key) {
			return nil
		}
		var keys []string
		for _, key := range w.EligibleAccounts {
			if weekly[key] {
				keys = append(keys, key)
			}
		}
		classes = append(classes, ResetWorkload{AccountKey: account.Key, EligibleAccounts: keys, BurnUnitsPerS: w.BurnPctPerS * float64(account.Multiplier)})
	}
	return classes
}

// Unpublished pool views also need to account for work that can enter from
// outside the pool or leave it. Its share of future demand is unknown.
func hasExternalWeeklyWorkload(rows []quota.Result, keys []string) bool {
	outside := func(key string) bool { return !slices.Contains(keys, key) }
	for _, r := range rows {
		if slices.ContainsFunc(r.WeeklyWorkloadSources, outside) {
			return true
		}
		w := r.Windows[quota.Window7Day]
		if w.RecentBurnRate != nil && *w.RecentBurnRate > 0 && slices.ContainsFunc(r.WeeklyEligibleAccounts, outside) {
			return true
		}
	}
	return false
}
