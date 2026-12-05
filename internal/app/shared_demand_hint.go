package app

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/resetcoord"
)

// SharedDemandHints writes a single portfolio hint to the coordinator. It uses
// the shared physical observations even when invoked on a smaller follower.
type SharedDemandHints struct {
	Client *resetcoord.Client
}

func (h SharedDemandHints) SetDemandHint(ctx context.Context, multiple float64, duration time.Duration) (*quota.DemandHint, error) {
	snapshot, err := h.Client.Read(ctx, "")
	if err != nil {
		return nil, err
	}
	hint, err := captureSharedDemandHint(snapshot.State, multiple, duration)
	if err != nil {
		return nil, err
	}
	_, err = h.Client.SetHint(ctx, resetcoord.HintRequest{PolicyRevision: snapshot.State.Policy.Revision, Hint: hint})
	if err != nil {
		return nil, err
	}
	return hint, nil
}

func (h SharedDemandHints) ClearDemandHint(ctx context.Context) error {
	snapshot, err := h.Client.Read(ctx, "")
	if err != nil {
		return err
	}
	_, err = h.Client.SetHint(ctx, resetcoord.HintRequest{PolicyRevision: snapshot.State.Policy.Revision})
	return err
}

func captureSharedDemandHint(state resetcoord.State, multiple float64, duration time.Duration) (*quota.DemandHint, error) {
	if state.RosterMismatch {
		return nil, errSharedRosterMismatch
	}
	now := time.Unix(state.Now, 0).UTC()
	hint := &quota.DemandHint{
		Start: now, Until: now.Add(duration), Multiplier: multiple,
		AccountRates: make(map[string]float64), OrdinaryAccountRates: make(map[string]float64), OrdinaryKnown: true,
	}
	if duration <= 0 || !hint.Valid() {
		return nil, errors.New("invalid demand hint duration or multiplier")
	}
	accounts := slices.Compact(slices.Sorted(slices.Values(state.Accounts)))
	observed := make(map[string]resetcoord.Observation, len(accounts))
	for _, account := range state.Observations {
		if previous, exists := observed[account.Account]; !exists || account.ObservedAt > previous.ObservedAt {
			observed[account.Account] = account
		}
	}
	if len(accounts) == 0 {
		return nil, errors.New("shared reset portfolio has no observed accounts")
	}

	classified := true
	for _, account := range accounts {
		o, found := observed[account]
		win, weekly := o.Windows[string(quota.Window7Day)]
		measured := win.RecentPctPerSecond != nil || win.RateSource == "observed"
		if !found || !weekly || !measured || o.ObservedAt < now.Add(-sharedObservationLifetime).Unix() ||
			o.ObservedAt > state.Now+5 || win.ResetAt != o.ResetAt || o.ResetAt <= state.Now {
			return nil, errors.New("shared portfolio needs fresh measured weekly burn for every account")
		}
		weight := float64(max(1, o.Multiplier))
		rate := win.BurnPctPerSecond
		if win.RecentPctPerSecond != nil {
			rate = *win.RecentPctPerSecond
		}
		if win.ForecastRatePctPerSecond != nil && win.ForecastUntil > state.Now {
			rate = *win.ForecastRatePctPerSecond
		}
		rate *= weight
		hint.AccountRates[account] = rate
		hint.ReferenceRate += rate
		if win.OrdinaryPctPerSecond == nil {
			hint.OrdinaryKnown = false
		} else {
			ordinary := weight * *win.OrdinaryPctPerSecond
			hint.OrdinaryAccountRates[account] = ordinary
			hint.OrdinaryRate += ordinary
		}
		if rate > 0 {
			eligible := slices.Compact(slices.Sorted(slices.Values(win.EligibleAccounts)))
			eligible = slices.DeleteFunc(eligible, func(key string) bool { return !slices.Contains(accounts, key) })
			if !slices.Contains(eligible, account) {
				classified = false
			} else {
				hint.Workloads = append(hint.Workloads, quota.DemandHintWorkload{
					AccountKey: account, EligibleAccounts: eligible, BurnUnitsPerS: rate,
				})
			}
		}
	}
	if !classified {
		hint.Workloads = nil
	}
	if !hint.OrdinaryKnown {
		hint.OrdinaryAccountRates = nil
		hint.OrdinaryRate = 0
	}
	if !hint.Valid() {
		return nil, errors.New("invalid shared weekly burn evidence")
	}
	return hint, nil
}
