package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

// SetDemandHint captures automatic observed demand before changing the forecast.
// Credential inventory supplies stable routing identities. The read does not
// enumerate credits, advance history or perform a redemption.
func (a *CodexResetApp) SetDemandHint(ctx context.Context, multiple float64, duration time.Duration) (*quota.DemandHint, error) {
	now := a.now()
	hint := &quota.DemandHint{Start: now, Until: now.Add(duration), Multiplier: multiple, AccountRates: make(map[string]float64)}
	if !hint.Valid() {
		return nil, errors.New("invalid demand hint duration or multiplier")
	}
	snapshot, err := a.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	usage, err := callResetUsage(ctx, a.Usage, now)
	if err != nil {
		return nil, err
	}
	reader, ok := a.History.(interface {
		ReadUsageEstimates(map[string][]quota.Result, int64) (history.RateEstimates, error)
	})
	if !ok || len(snapshot.Accounts) == 0 {
		return nil, errors.New("insufficient recent weekly burn history for Codex demand")
	}
	estimates, err := reader.ReadUsageEstimates(map[string][]quota.Result{string(provider.Codex): usage}, now.Unix())
	if err != nil {
		return nil, err
	}
	ordinary, haveOrdinary := a.History.(interface {
		OrdinaryWorkloadRate(history.BurnRateKey, time.Time) (float64, bool)
	})
	hint.OrdinaryKnown = haveOrdinary
	if haveOrdinary {
		hint.OrdinaryAccountRates = make(map[string]float64)
	}
	for _, account := range snapshot.Accounts {
		result, mismatch := matchResetUsage(account, usage)
		weekly, hasWeekly := result.Windows[quota.Window7Day]
		if mismatch != "" || !result.IsUsable() || result.Error != nil || result.CacheAge > 0 || !hasWeekly || weekly.ResetAtUnix <= now.Unix() {
			return nil, errors.New("current Codex weekly observations are incomplete")
		}
		id := result.AccountID
		if id == "" {
			id = result.Email
		}
		key := history.BurnRateKey{ProviderID: string(provider.Codex), AccountKey: id, Window: string(quota.Window7Day)}
		estimate, ok := estimates.Get(key)
		if !ok || estimate.RecentRatePctPerS == nil {
			return nil, fmt.Errorf("insufficient recent weekly burn history for %s", account.Email)
		}
		weight := float64(quota.ExtractMultiplier(result.RateLimitTier))
		reference := *estimate.RecentRatePctPerS
		if forecast := estimate.WorkloadForecast; forecast != nil && forecast.Until.After(now) {
			reference = forecast.Rate
		}
		rate := weight * reference
		hint.AccountRates[string(account.AccountKey)] = rate
		hint.ReferenceRate += rate
		if hint.OrdinaryKnown {
			value, found := ordinary.OrdinaryWorkloadRate(key, now)
			if found {
				hint.OrdinaryAccountRates[string(account.AccountKey)] = weight * value
				hint.OrdinaryRate += weight * value
			} else {
				hint.OrdinaryKnown = false
				hint.OrdinaryAccountRates = nil
				hint.OrdinaryRate = 0
			}
		}
	}
	hint.Workloads = captureHintWorkloads(a.History, hint)
	if !hint.Valid() {
		return nil, errors.New("invalid weekly burn evidence")
	}
	if err := a.replaceDemandHint(ctx, hint); err != nil {
		return nil, err
	}
	return hint, nil
}

// Freeze only fully attributed work. A missing or changed routing class
// cannot assign an observed quota delta to a specific eligibility set.
func captureHintWorkloads(source CodexResetHistory, hint *quota.DemandHint) []quota.DemandHintWorkload {
	reader, ok := source.(interface {
		ReadWorkload(time.Time) (history.WorkloadSnapshot, error)
	})
	if !ok {
		return nil
	}
	snapshot, err := reader.ReadWorkload(hint.Start)
	if err != nil {
		return nil
	}
	var classes []quota.DemandHintWorkload
	for _, key := range slices.Sorted(maps.Keys(hint.AccountRates)) {
		rate := hint.AccountRates[key]
		if rate == 0 {
			continue
		}
		eligible := snapshot.CodexEligibleAccounts(key, hint.Start)
		eligible = slices.DeleteFunc(eligible, func(account string) bool { _, ok := hint.AccountRates[account]; return !ok })
		if len(eligible) == 0 {
			return nil
		}
		classes = append(classes, quota.DemandHintWorkload{AccountKey: key, EligibleAccounts: eligible, BurnUnitsPerS: rate})
	}
	return classes
}

// ClearDemandHint is local policy management and works without a running proxy.
func (a *CodexResetApp) ClearDemandHint(ctx context.Context) error {
	return a.replaceDemandHint(ctx, nil)
}

var errNoDemandHint = errors.New("no workload hint to clear")

func (a *CodexResetApp) replaceDemandHint(ctx context.Context, hint *quota.DemandHint) error {
	if a.Schedule == nil {
		return errors.New("Codex planning state unavailable")
	}
	_, err := a.Schedule.Update(ctx, func(s *codex.ResetAutomationState) error {
		if hint == nil && s.DemandHint == nil {
			return errNoDemandHint
		}
		if s.Revision == 0 {
			s.HintOnly = true
		}
		s.DemandHint = hint
		s.WeeklyPlan = nil
		if s.Mode == codex.ResetAutomationAdaptive {
			s.PlanValid = false
			s.NextReplanAt = nil
			s.NextPace = nil
		}
		return nil
	})
	if errors.Is(err, errNoDemandHint) {
		return nil
	}
	return err
}
