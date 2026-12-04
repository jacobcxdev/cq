package main

import (
	"context"
	"slices"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/quota"
)

func loadCodexResetForecast(ctx context.Context, now, announced time.Time) map[string]quota.BankedResetForecast {
	deps, err := localCodexResetScheduleDependencies()
	if err != nil {
		return nil
	}
	return codexResetForecastFrom(ctx, now, announced, deps.App.Schedule, deps.ExecutorStatus)
}

func codexResetForecastFrom(
	ctx context.Context,
	now, announced time.Time,
	store *codex.ResetAutomationStore,
	executorStatus func(context.Context) proxy.CodexResetSchedulerStatus,
) map[string]quota.BankedResetForecast {
	state, err := store.Load()
	if err != nil {
		return nil
	}
	state = state.WithAnnouncedReset(now, announced)

	forecasts := make(map[string]quota.BankedResetForecast)
	if state.DemandHint.Active(now) {
		for key := range state.DemandHint.AccountRates {
			forecasts[key] = quota.BankedResetForecast{DemandHint: state.DemandHint}
		}
	}
	unresolved := make(map[codex.AccountKey]bool)
	for _, entry := range state.Entries {
		if entry.Claimed() ||
			(entry.State == codex.ResetAutomationBlocked && entry.LastError == "consume_indeterminate") {
			unresolved[entry.AccountKey] = true
		}
		if entry.State != codex.ResetAutomationCompleted || entry.Outcome != codex.ConsumeReset ||
			entry.UpdatedAt.IsZero() || entry.UpdatedAt.After(now) {
			continue
		}
		key := string(entry.AccountKey)
		forecast := forecasts[key]
		if redeemedAt := entry.UpdatedAt.Unix(); redeemedAt > forecast.LastRedeemedAtUnix {
			forecast.LastRedeemedAtUnix = redeemedAt
			forecasts[key] = forecast
		}
	}

	if !state.Enabled {
		return forecasts
	}
	adaptiveReady := state.FreshAdaptivePlan(now)
	upcoming := make(map[string][]int64)
	for _, entry := range state.Entries {
		if entry.State != codex.ResetAutomationPending || entry.At == nil || entry.At.Before(now) ||
			unresolved[entry.AccountKey] ||
			(state.Mode == codex.ResetAutomationAdaptive && !entry.Pinned && !adaptiveReady) {
			continue
		}
		if (entry.ExpiresAt != nil && !entry.At.Before(*entry.ExpiresAt)) ||
			(entry.NextAttemptAt != nil && entry.NextAttemptAt.After(*entry.At)) {
			continue
		}
		key := string(entry.AccountKey)
		upcoming[key] = append(upcoming[key], entry.At.Unix())
	}

	plan := state.FreshWeeklyPlan(now, announced)
	if len(upcoming) == 0 && plan == nil {
		return forecasts
	}
	status := executorStatus(ctx)
	if !status.Running || status.State != "running" || status.LastError != "" {
		return forecasts
	}
	if plan != nil {
		for _, key := range plan.Accounts {
			forecast := forecasts[key]
			forecast.WeeklyPlan = plan
			forecasts[key] = forecast
		}
	}
	for key, scheduled := range upcoming {
		slices.Sort(scheduled)
		forecast := forecasts[key]
		forecast.ScheduledAtUnix = slices.Compact(scheduled)
		forecasts[key] = forecast
	}
	return forecasts
}
