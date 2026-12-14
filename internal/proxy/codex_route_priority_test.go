package proxy

import (
	"slices"
	"testing"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

// Freeze complete fallback order as well as the selected account. Reranking
// must never make a bound continuation portable.
func TestCodexRoutePolicySpendPriorityParity(t *testing.T) {
	early := time.Unix(2_000_000_000, 0)
	late := early.Add(time.Hour)
	candidate := func(key codex.AccountKey, deadline time.Time, remaining int) CodexRoutePolicyCandidate {
		c := routePolicyCandidate(key, CapacityPositive, remaining)
		c.QuotaSpendDeadline = deadline
		return c
	}
	weighted := candidate("weighted", late, 10)
	weighted.WeeklyPlanWeight = 1
	paid := candidate("paid", early, 100)
	paid.IncludedQuotaExhausted = true
	paid.WeeklyPlanWeight = 2
	system := candidate("system", early, 90)
	system.SystemAccount = true
	creditSystem := candidate("credit-system", early, 100)
	creditSystem.SystemAccount, creditSystem.UsesCreditDeadline = true, true
	creditA := candidate("credit-a", early, 5)
	creditB := candidate("credit-b", early, 95)
	creditA.UsesCreditDeadline, creditB.UsesCreditDeadline = true, true
	blocked := candidate("blocked", early, 100)
	blocked.Routable = false
	depleted := routePolicyCandidate("depleted", CapacityZero, 0)
	depleted.QuotaSpendDeadline = early
	candidates := []CodexRoutePolicyCandidate{
		candidate("undated", time.Time{}, 100), creditB, paid, weighted, blocked,
		creditA, system, candidate("later", late, 100), depleted, creditSystem,
		candidate("natural", early, 60), candidate("affinity", early, 2),
	}
	for _, bound := range []codex.AccountKey{"", "undated"} {
		hints := CodexRoutePolicyHints{DefaultAccountKey: "undated", AffinityAccountKey: "affinity", BoundAccountKey: bound}
		for range 2 {
			plan, err := BuildCodexRoutePlan(t.Context(), candidates, hints)
			if err != nil || plan.Status() != CodexRoutePlanReady {
				t.Fatalf("bound %q: status %v, error %v", bound, plan.Status(), err)
			}
			if bound != "" {
				assertRoutePolicyAccounts(t, plan, bound)
			} else {
				assertRoutePolicyAccounts(t, plan, "weighted", "affinity", "natural", "system", "credit-a", "credit-b", "credit-system", "later", "undated", "paid")
			}
			slices.Reverse(candidates)
		}
	}
}
