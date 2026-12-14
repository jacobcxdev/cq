package quota

import "time"

// SharedBudgetReport describes a subscription allowance shared across models.
// Memberships sharing a workspace draw on the same allowance.
type SharedBudgetReport struct {
	NaturalSpend *NaturalSpend `json:"natural_spend,omitempty"`
	ProviderID   string        `json:"provider_id"`
	ProviderName string        `json:"provider_name"`
	Plan         string        `json:"plan,omitempty"`
	Email        string        `json:"email,omitempty"`
	Icon         string        `json:"-"`
	ExtraUsage   *ExtraCredits `json:"extra_usage,omitempty"`
	// An empty list means that no allowance windows were available.
	Windows []SharedBudgetWindow `json:"windows,omitempty"`
}

// SharedBudgetWindow records the provider's remaining allowance, in percent.
// ResetAtUnix is zero when the provider reports no reset time.
type SharedBudgetWindow struct {
	Name         string  `json:"name"`
	RemainingPct float64 `json:"remaining_pct"`
	ResetAtUnix  int64   `json:"reset_at_unix,omitempty"`
}

// SharedBudgetDeadline uses the earlier long allowance. The rolling limit
// gates spending and supplies a deadline when neither long limit is present.
// A passed reset leaves the new balance unknown until the next observation.
func SharedBudgetDeadline(result Result, now time.Time) (time.Time, WindowName, bool) {
	if !result.IsUsable() {
		return time.Time{}, "", false
	}
	windows := []WindowName{Window7Day, "1mo", Window5Hour}
	for _, name := range windows {
		w, ok := result.Windows[name]
		if ok && w.RemainingPercent() == 0 && (w.ResetAtUnix == 0 || w.ResetAtUnix > now.Unix()) {
			return time.Time{}, name, true
		}
	}
	weekly, hasWeekly := result.Windows[Window7Day]
	monthly, hasMonthly := result.Windows["1mo"]
	if hasMonthly && (!hasWeekly || monthly.ResetAtUnix < weekly.ResetAtUnix) {
		windows[0], windows[1] = windows[1], windows[0]
	}
	if !hasMonthly && !hasWeekly {
		windows = windows[2:]
	}
	return NaturalSpendDeadline(result, now, windows...), windows[0], false
}
