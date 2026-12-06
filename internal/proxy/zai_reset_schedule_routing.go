package proxy

import (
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
	if portable, _ := ctx.Value(zaiPortableWebSocketKey{}).(bool); !portable || s == nil || s.Store == nil || len(accounts) < 2 || accounts[0].Transport == "zcode-start" || !portableSharedBudgetInput(body) {
		return accounts
	}
	state, err := s.Store.Load()
	plan := state.AdaptivePlan
	if err != nil || !state.Enabled || !state.Adaptive || plan == nil || now.Before(plan.AsOf) || now.Sub(plan.AsOf) > 2*time.Minute {
		return accounts
	}
	quotaByID := make(map[string]quota.Result, len(results))
	for _, result := range results {
		if zaiprov.IsCodingPlanQuota(result) {
			quotaByID[result.AccountID] = result
		}
	}
	unavailable := zaiUnavailableAccounts(results, now)
	transportByID := make(map[string]string, len(accounts))
	for _, account := range accounts {
		transportByID[account.ID] = account.Transport
	}
	eligible := make(map[string]time.Time)
	for _, account := range plan.Accounts {
		usage := quotaByID[account.AccountID]
		short, hasShort := usage.Windows[quota.Window5Hour]
		weekly, hasWeekly := usage.Windows[quota.Window7Day]
		transport, present := transportByID[account.AccountID]
		if !present || account.RoutingTransport != transport || account.RoutingTier != usage.RateLimitTier || usage.RateLimitTier == "" ||
			unavailable[account.AccountID] != zaiEligible || !hasShort || !hasWeekly ||
			short.RemainingPercent() <= 0 || weekly.RemainingPercent() <= 0 || short.ResetAtUnix <= now.Unix() || weekly.ResetAtUnix <= now.Unix() {
			continue
		}
		for name, forecast := range account.Windows {
			window, exists := usage.Windows[name]
			deadline := forecast.RoutingDeadline
			if exists && forecast.AtRisk > 0 && forecast.RecommendedPacePct != nil && *forecast.RecommendedPacePct > 100 &&
				deadline != nil && deadline.After(now) && deadline.Unix() <= window.ResetAtUnix &&
				(eligible[account.AccountID].IsZero() || deadline.Before(eligible[account.AccountID])) {
				eligible[account.AccountID] = *deadline
			}
		}
	}
	best, soonest := 0, eligible[accounts[0].ID]
	preferredTier := quotaByID[accounts[0].ID].RateLimitTier
	for i, account := range accounts[1:] {
		deadline := eligible[account.ID]
		if account.Transport == accounts[0].Transport && quotaByID[account.ID].RateLimitTier == preferredTier && !deadline.IsZero() && (soonest.IsZero() || deadline.Before(soonest)) {
			best, soonest = i+1, deadline
		}
	}
	if best == 0 {
		return accounts
	}
	ordered := slices.Clone(accounts)
	copy(ordered[1:best+1], ordered[:best])
	ordered[0] = accounts[best]
	return ordered
}
