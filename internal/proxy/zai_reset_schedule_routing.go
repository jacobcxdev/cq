package proxy

import (
	"cmp"
	"context"
	"slices"
	"time"

	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/quota"
)

// Set only for requests reconstructed by the WebSocket full-history bridge.
// Ordinary HTTP requests can yield opaque continuations owned by the first
// account and must retain the configured preference.
type zaiPortableWebSocketKey struct{}

func (s *ZAIResetScheduler) prioritisePortable(ctx context.Context, accounts []zaiprov.Account, results []quota.Result, body []byte, now time.Time) []zaiprov.Account {
	if portable, _ := ctx.Value(zaiPortableWebSocketKey{}).(bool); !portable || len(accounts) < 2 || accounts[0].Transport == "zcode-start" || !portableSharedBudgetInput(body) {
		return accounts
	}
	var plan *ZAIAdaptiveResetPlan
	if s != nil && s.Store != nil {
		state, err := s.Store.Load()
		if err == nil && state.Enabled && state.Adaptive && state.AdaptivePlan != nil && !now.Before(state.AdaptivePlan.AsOf) && now.Sub(state.AdaptivePlan.AsOf) <= 2*time.Minute {
			plan = state.AdaptivePlan
		}
	}
	quotaByID := make(map[string]quota.Result, len(results))
	for _, result := range results {
		if zaiprov.IsCodingPlanQuota(result) {
			quotaByID[result.AccountID] = result
		}
	}
	unavailable := zaiUnavailableAccounts(results, now)
	tier := quotaByID[accounts[0].ID].RateLimitTier
	if tier == "" {
		return accounts
	}
	deadlines := make(map[string]time.Time, len(accounts))
	var slots []int
	var ranked []zaiprov.Account
	for i, account := range accounts {
		usage := quotaByID[account.ID]
		if account.Transport != accounts[0].Transport || usage.RateLimitTier != tier || unavailable[account.ID] != zaiEligible {
			continue
		}
		deadlines[account.ID] = quota.ZAISpendDeadline(usage, now)
		slots = append(slots, i)
		ranked = append(ranked, account)
	}
	if len(slots) < 2 {
		return accounts
	}
	credit := make(map[string]bool)
	if plan != nil {
		for _, account := range plan.Accounts {
			current, ok := deadlines[account.AccountID]
			if !ok || account.RoutingTransport != accounts[0].Transport || account.RoutingTier != tier {
				continue
			}
			for name, forecast := range account.Windows {
				window, exists := quotaByID[account.AccountID].Windows[name]
				d := forecast.RoutingDeadline
				if exists && forecast.AtRisk > 0 && forecast.RecommendedPacePct != nil && *forecast.RecommendedPacePct > 100 && d != nil && d.After(now) && d.Unix() <= window.ResetAtUnix && d.Before(current) {
					current = *d
					credit[account.AccountID] = true
				}
			}
			deadlines[account.AccountID] = current
		}
	}
	// Sort all comparable retries, keeping undated choices last and incompatible slots untouched.
	slices.SortStableFunc(ranked, func(a, b zaiprov.Account) int {
		if order := quota.CompareSpendPriority(deadlines[a.ID], deadlines[b.ID], credit[a.ID], credit[b.ID]); order != 0 || deadlines[a.ID].IsZero() || credit[a.ID] {
			return order
		}
		return cmp.Compare(quotaByID[a.ID].Windows[quota.Window7Day].ResetAtUnix, quotaByID[b.ID].Windows[quota.Window7Day].ResetAtUnix)
	})
	ordered := slices.Clone(accounts)
	for i, slot := range slots {
		ordered[slot] = ranked[i]
	}
	return ordered
}
