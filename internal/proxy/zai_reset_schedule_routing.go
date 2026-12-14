package proxy

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/history"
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
		if _, short := usage.Windows[quota.Window5Hour]; short {
			if _, weekly := usage.Windows[quota.Window7Day]; weekly {
				deadlines[account.ID] = quota.NaturalSpendDeadline(usage, now, quota.Window7Day, quota.Window5Hour)
			}
		}
		slots = append(slots, i)
		ranked = append(ranked, account)
	}
	if len(slots) < 2 {
		return accounts
	}
	if s != nil && s.ReadUsageEstimates != nil {
		estimates := s.routingRates.read(s, results, now)
		for _, a := range ranked {
			usage := quotaByID[a.ID]
			week, short := usage.Windows[quota.Window7Day], usage.Windows[quota.Window5Hour]
			weeklyRate := estimates[history.BurnRateKey{ProviderID: "zai", AccountKey: a.ID, Window: string(quota.Window7Day)}].RecentRatePctPerS
			shortRate := estimates[history.BurnRateKey{ProviderID: "zai", AccountKey: a.ID, Window: string(quota.Window5Hour)}].RecentRatePctPerS
			if !deadlines[a.ID].IsZero() && weeklyRate != nil && shortRate != nil {
				deadlines[a.ID] = quota.ConstrainedSpendDeadline(deadlines[a.ID], week.RemainingPercent(), *weeklyRate, time.Unix(short.ResetAtUnix, 0), quota.PeriodFor(quota.Window5Hour), *shortRate)
			}
		}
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

// Do not parse history on every streamed tool call. A changed allowance or
// reset clock invalidates the estimate immediately, even within the minute.
type zaiRoutingRates struct {
	mu           sync.Mutex
	at           time.Time
	observations []zaiRateObservation
	estimates    history.RateEstimates
}

type zaiRateObservation struct {
	id, tier              string
	shortReset, weekReset int64
	short, week           float64
}

func (r *zaiRoutingRates) read(s *ZAIResetScheduler, results []quota.Result, now time.Time) history.RateEstimates {
	observations := make([]zaiRateObservation, 0, len(results))
	for _, result := range results {
		short, week := result.Windows[quota.Window5Hour], result.Windows[quota.Window7Day]
		observations = append(observations, zaiRateObservation{result.AccountID, result.RateLimitTier, short.ResetAtUnix, week.ResetAtUnix, short.RemainingPercent(), week.RemainingPercent()})
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if now.Before(r.at) || now.Sub(r.at) >= time.Minute || !slices.Equal(r.observations, observations) {
		estimates, err := s.ReadUsageEstimates(map[string][]quota.Result{"zai": results}, now.Unix())
		if err != nil {
			estimates = nil
		}
		r.at, r.observations, r.estimates = now, observations, estimates
	}
	return r.estimates
}
